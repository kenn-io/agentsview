package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestIngestionConfigReadsOneReloadedSnapshot(t *testing.T) {
	// Each reload returns one of two configurations whose disabled providers
	// and roots belong together. A reader must never mix them.
	snapshots := []config.Config{
		{
			AgentDirs:      map[parser.AgentType][]string{parser.AgentClaude: {"/a"}},
			DisabledAgents: []parser.AgentType{parser.AgentGemini},
		},
		{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {"/b"}},
		},
	}
	var reloads atomic.Int64
	s := &Server{
		ingestionReloader: func(context.Context) (config.Config, error) {
			return snapshots[reloads.Add(1)%2], nil
		},
	}
	s.cfg.AdoptSessionSources(snapshots[0])
	s.activeDisabledAgents = snapshots[0].DisabledAgents

	rollback := map[string]any{"disabled_agents": []parser.AgentType{}}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			assert.NoError(t, s.applyIngestionSettings(t.Context(), rollback))
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 200 {
				cfg := s.ingestionConfig()
				dirs := cfg.AgentDirs[parser.AgentClaude]
				if len(cfg.DisabledAgents) == 0 {
					assert.Equal(t, []string{"/b"}, dirs)
				} else {
					assert.Equal(t, []string{"/a"}, dirs)
				}
			}
		})
	}
	wg.Wait()
}

func TestSettingsReportsSessionSources(t *testing.T) {
	source := config.SessionSource{Agent: parser.AgentGemini, Dir: "/sessions/other", Machine: "host-a"}
	s := &Server{db: dbtest.OpenTestDB(t), cfg: config.Config{SessionSources: []config.SessionSource{source}}}
	response, err := s.humaGetSettings(t.Context(), &emptyInput{})
	require.NoError(t, err)
	data, err := json.Marshal(response.Body)
	require.NoError(t, err)
	var decoded settingsResponse
	require.NoError(t, json.Unmarshal(data, &decoded))
	for _, provider := range decoded.SessionProviders {
		if provider.ID == parser.AgentGemini {
			assert.Equal(t, []config.SessionSource{source}, provider.SessionSources)
			return
		}
	}
	require.FailNow(t, "Gemini provider missing")
}

func TestScanFolderValidationDoesNotBlockSettingsRead(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	s := &Server{db: dbtest.OpenTestDB(t), cfg: config.Config{DataDir: t.TempDir()}, scanFolderCheck: func(context.Context, string) error {
		close(entered)
		<-unblock
		return nil
	}}
	dirs := map[string][]string{"gemini": {t.TempDir()}}
	done := make(chan error, 1)
	finished := make(chan struct{})
	t.Cleanup(func() { release(); <-finished })
	go func() {
		defer close(finished)
		_, err := s.humaUpdateSettings(t.Context(), &settingsInput{Body: settingsUpdateRequest{ScanDirs: &dirs}})
		done <- err
	}()
	<-entered
	read := make(chan error, 1)
	go func() { _, err := s.humaGetSettings(t.Context(), &emptyInput{}); read <- err }()
	select {
	case err := <-read:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "settings read blocked on folder validation")
	}
	release()
	require.NoError(t, <-done)
}

func TestScanFolderReloadDuringFirstManualSync(t *testing.T) {
	t.Run("overlapping saves apply latest folders", func(t *testing.T) {
		first, latest := t.TempDir(), t.TempDir()
		engine := syncpkg.NewEngine(t.Context(), dbtest.OpenTestDB(t), syncpkg.EngineConfig{})
		t.Cleanup(engine.Close)
		var saved atomic.Pointer[config.Config]
		saved.Store(&config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {first}}})
		s := &Server{onDemandEngine: engine, ingestionReloader: func(context.Context) (config.Config, error) { return *saved.Load(), nil }}
		s.onDemandReconfigureMu.Lock()
		release := sync.OnceFunc(s.onDemandReconfigureMu.Unlock)
		t.Cleanup(release)
		require.NoError(t, s.applyIngestionSettings(t.Context(), map[string]any{"restore_agent_dirs": map[parser.AgentType][]string{}}))
		saved.Store(&config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {latest}}})
		require.NoError(t, s.applyIngestionSettings(t.Context(), map[string]any{"restore_agent_dirs": map[parser.AgentType][]string{}}))
		release()
		require.Eventually(t, func() bool {
			return slices.Equal([]string{latest}, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, s.Shutdown(t.Context()))
		assert.Equal(t, []string{latest}, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
	})
	t.Run("engine created mid-reload is reconfigured", func(t *testing.T) {
		oldRoot, newRoot := t.TempDir(), t.TempDir()
		database := dbtest.OpenTestDB(t)
		reloaded, proceed := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(proceed) })
		t.Cleanup(release)
		s := &Server{db: database, cfg: config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {oldRoot}}}, ingestionReloader: func(context.Context) (config.Config, error) {
			close(reloaded)
			<-proceed
			return config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {newRoot}}}, nil
		}}
		result := make(chan error, 1)
		go func() {
			result <- s.applyIngestionSettings(t.Context(), map[string]any{"restore_agent_dirs": map[parser.AgentType][]string{}})
		}()
		<-reloaded
		engine := s.syncEngineForLocal(t.Context(), database)
		t.Cleanup(engine.Close)
		assert.Equal(t, []string{oldRoot}, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
		release()
		require.NoError(t, <-result)
		require.Eventually(t, func() bool {
			return slices.Equal([]string{newRoot}, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, s.Shutdown(t.Context()))
	})
	t.Run("save returns while sync holds engine", func(t *testing.T) {
		root := t.TempDir()
		engine := syncpkg.NewEngine(t.Context(), dbtest.OpenTestDB(t), syncpkg.EngineConfig{})
		t.Cleanup(engine.Close)
		entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(func() { releaseOnce(); <-finished })
		go func() {
			defer close(finished)
			_ = engine.RunExclusive(func() error { close(entered); <-release; return nil })
		}()
		<-entered
		s := &Server{onDemandEngine: engine, ingestionReloader: func(context.Context) (config.Config, error) {
			return config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}, nil
		}}
		result := make(chan error, 1)
		go func() {
			result <- s.applyIngestionSettings(t.Context(), map[string]any{"restore_agent_dirs": map[parser.AgentType][]string{}})
		}()
		require.NoError(t, <-result)
		assert.Equal(t, []string{root}, s.ingestionConfig().AgentDirs[parser.AgentGemini])
		releaseOnce()
		require.Eventually(t, func() bool {
			return slices.Equal(engine.ReconciliationRootsForAgent(string(parser.AgentGemini)), []string{root})
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestScanFolderSaveAfterReloadCancelsRequestWithoutEngine(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &Server{db: dbtest.OpenTestDB(t), cfg: config.Config{DataDir: dataDir}, ingestionReloader: func(context.Context) (config.Config, error) {
		cfg, err := config.LoadReadOnlyAt(dataDir)
		cancel()
		return cfg, err
	}}
	dirs := map[string][]string{"gemini": {root}}
	response, err := s.humaUpdateSettings(ctx, &settingsInput{Body: settingsUpdateRequest{ScanDirs: &dirs}})
	require.NoError(t, err)
	assert.Equal(t, []string{root}, response.Body.AgentDirs["gemini"])
	saved, err := config.LoadReadOnlyAt(dataDir)
	require.NoError(t, err)
	assert.Equal(t, []string{root}, saved.SavedAgentDirs(parser.AgentGemini))
}

func TestIngestionConfigKeepsPrivacySettingsUntilRestart(t *testing.T) {
	dataDir, startupFolder, savedFolder := t.TempDir(), t.TempDir(), t.TempDir()
	startup := config.Config{
		DataDir:                        dataDir,
		ArchiveContent:                 config.ArchiveContentTranscripts,
		SyncIncludeCwdPrefixes:         []string{startupFolder},
		ResultContentBlockedCategories: []string{"Read"},
	}
	s := New(startup, dbtest.OpenTestDB(t), nil, WithIngestionReloader(func(context.Context) (config.Config, error) {
		return config.LoadReadOnlyAt(dataDir)
	}))
	content := "usage"
	folders := []string{savedFolder}
	categories := []string{"Bash"}
	disabled := []string{"gemini"}
	_, err := s.humaUpdateSettings(t.Context(), &settingsInput{Body: settingsUpdateRequest{
		ArchiveContent: &content, SyncIncludeCwdPrefixes: &folders,
		ResultContentBlockedCategories: &categories, DisabledAgents: &disabled,
	}})
	require.NoError(t, err)
	got := s.ingestionConfig()
	assert.Equal(t, startup.ArchiveContent, got.ArchiveContent)
	assert.Equal(t, startup.SyncIncludeCwdPrefixes, got.SyncIncludeCwdPrefixes)
	assert.Equal(t, startup.ResultContentBlockedCategories, got.ResultContentBlockedCategories)
	assert.Equal(t, []parser.AgentType{parser.AgentGemini}, got.DisabledAgents)
	got.SyncIncludeCwdPrefixes[0] = savedFolder
	got.ResultContentBlockedCategories[0] = "Bash"
	again := s.ingestionConfig()
	assert.Equal(t, startup.SyncIncludeCwdPrefixes, again.SyncIncludeCwdPrefixes)
	assert.Equal(t, startup.ResultContentBlockedCategories, again.ResultContentBlockedCategories)
	t.Run("first on-demand sync", func(t *testing.T) {
		dataDir, root, project, other := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
		const sessionID = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
		path := filepath.Join(root, "2026", "08", "31", "rollout-2026-08-31T10-00-00-"+sessionID+".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(sessionID, project, "codex_cli_rs", "2026-08-31T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "example prompt", "2026-08-31T10:00:01Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-1", map[string]any{"cmd": "echo example"}, "2026-08-31T10:00:02Z"),
			testjsonl.CodexFunctionCallOutputJSON("call-1", "example output", "2026-08-31T10:00:03Z"),
		)), 0o600))
		database := dbtest.OpenTestDB(t)
		s := New(config.Config{DataDir: dataDir, AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, ArchiveContent: config.ArchiveContentFull, SyncIncludeCwdPrefixes: []string{project}, ResultContentBlockedCategories: []string{"Bash"}}, database, nil)
		content, folders, categories := "usage", []string{other}, []string{}
		_, err := s.humaUpdateSettings(t.Context(), &settingsInput{Body: settingsUpdateRequest{ArchiveContent: &content, SyncIncludeCwdPrefixes: &folders, ResultContentBlockedCategories: &categories}})
		require.NoError(t, err)
		engine := s.syncEngineForLocal(t.Context(), database)
		t.Cleanup(engine.Close)
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
		require.NoError(t, err)
		require.Len(t, page.Sessions, 1)
		messages, err := database.GetAllMessages(t.Context(), page.Sessions[0].ID)
		require.NoError(t, err)
		var promptFound, blockedResultFound bool
		for _, msg := range messages {
			promptFound = promptFound || strings.Contains(msg.Content, "example prompt")
			for _, call := range msg.ToolCalls {
				if call.ToolName == "exec_command" {
					blockedResultFound = call.ResultContent == "" && call.ResultContentLength > 0
				}
			}
		}
		assert.True(t, promptFound)
		assert.True(t, blockedResultFound)
	})
}

func TestSavedProjectFolderFiltersSessionsAfterRestart(t *testing.T) {
	dataDir, root, project, other := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	database := dbtest.OpenTestDB(t)
	s := New(config.Config{Host: "127.0.0.1", DataDir: dataDir}, database, nil)
	body, err := json.Marshal(map[string]any{"sync_include_cwd_prefixes": []string{project}})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/settings", strings.NewReader(string(body)))
	req.Host = "127.0.0.1:0"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// A restarted server reads the persisted policy and discovers new sessions.
	loaded, err := config.LoadReadOnlyAt(dataDir)
	require.NoError(t, err)
	loaded.AgentDirs = map[parser.AgentType][]string{parser.AgentCodex: {root}}
	for _, session := range []struct{ id, cwd string }{
		{"019eb791-cf7d-75c1-8439-9ed74c1229e1", project},
		{"019eb791-cf7d-75c1-8439-9ed74c1229e2", other},
	} {
		path := filepath.Join(root, "2026", "08", "31", "rollout-2026-08-31T10-00-00-"+session.id+".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(session.id, session.cwd, "codex_cli_rs", "2026-08-31T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "example prompt", "2026-08-31T10:00:01Z"),
		)), 0o600))
	}
	restarted := New(loaded, database, nil)
	engine := restarted.syncEngineForLocal(t.Context(), database)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, project, page.Sessions[0].Cwd)
}
