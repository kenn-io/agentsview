package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/vector"
	"go.kenn.io/kit/embedlocal"
)

func TestSwitchDrainWaitsForBuildStartedDuringRecall(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	started, unblock := make(chan struct{}, 1), make(chan struct{})
	var unblockOnce sync.Once
	t.Cleanup(func() { unblockOnce.Do(func() { close(unblock) }) })
	oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-unblock
		writeEmbeddingsResponse(t, w, len(req.Input), 3)
	}))
	t.Cleanup(oldServer.Close)
	writeEmbeddingsTestConfig(t, dir, oldServer.URL+"/v1")
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	dbtest.SeedSessionWithMessages(t, database, "session-one", "sample", []db.Message{dbtest.UserMsg("session-one", 0, "message")})
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { unblockOnce.Do(func() { close(unblock) }); assert.NoError(t, owner.Close()) })
	ln, port := listenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	handler := server.New(cfg, database, nil, owner.ServerOptions()...).Handler()
	var once sync.Once
	startTestServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/embeddings/status" && r.URL.Query().Get("store") == "recall" {
			once.Do(func() { assert.NoError(t, owner.Manager("").StartBuild(vector.BuildRequest{})) })
		}
		handler.ServeHTTP(w, r)
	}))
	writeDaemonRuntimeForTest(t, dir, "127.0.0.1", port, "test", false)
	restartErr := errors.New("restart stopped for test")
	oldRestart := restartEmbeddingsDaemon
	restartEmbeddingsDaemon = func(context.Context, io.Writer) error { return restartErr }
	t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })
	newEndpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"
	result := make(chan error, 1)
	const waitMessage = "Waiting for the current embedding build or setup to finish"
	var output syncBuffer
	go func() {
		result <- runEmbeddingsSwitch(t.Context(), &output, newEndpoint, "new-model", 3, "", "", false)
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "message build did not start")
	}
	require.Eventually(t, func() bool {
		return strings.Contains(output.String(), waitMessage)
	}, 10*time.Second, 10*time.Millisecond)
	select {
	case err := <-result:
		require.FailNow(t, fmt.Sprintf("switch finished while build was active: %v", err))
	default:
	}
	unblockOnce.Do(func() { close(unblock) })
	select {
	case err := <-result:
		require.ErrorIs(t, err, restartErr)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "switch did not finish after build")
	}
	assert.Equal(t, 1, strings.Count(output.String(), waitMessage))
}

func TestSwitchDrainBlocksBuildsUntilCanceled(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"
	writeEmbeddingsTestConfig(t, dir, endpoint)
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, owner.Close()) })
	ln, port := listenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	srv := startTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
	client := embeddingsDaemonClient{baseURL: srv.URL}
	release, err := client.pauseBuilds(t.Context(), io.Discard, nil)
	require.NoError(t, err)
	t.Cleanup(release)
	embeddingRequest(t, srv.Client(), srv.URL, "DELETE", "/api/v1/embeddings/setup", "application/json", nil, 409)
	status, err := owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.CanTurnOff)
	manager := owner.Manager("")
	require.NotNil(t, manager)
	require.ErrorIs(t, manager.StartBuild(vector.BuildRequest{}), vector.ErrBuildRunning)
	_, err = client.pauseBuilds(t.Context(), io.Discard, nil)
	require.ErrorContains(t, err, "already running")
	require.ErrorIs(t, manager.StartBuild(vector.BuildRequest{}), vector.ErrBuildRunning)
	release()
	require.Eventually(t, func() bool {
		return manager.StartBuild(vector.BuildRequest{}) == nil
	}, 10*time.Second, 10*time.Millisecond)
	manager.Wait()
}

func TestSwitchDrainStaysClosedDuringShutdown(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"
	writeEmbeddingsTestConfig(t, dir, endpoint)
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	owner, err := newLiveVectorServing(ctx, cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, owner.Close()) })
	ln, port := listenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	srv := startTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
	requestCtx, stopRequest := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(stopRequest)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, srv.URL+"/api/v1/embeddings/switch-drain", nil)
	require.NoError(t, err)
	req.Header.Set("Origin", srv.URL)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	scanner := bufio.NewScanner(resp.Body)
	require.True(t, scanner.Scan())
	require.Equal(t, "event: ready", scanner.Text())
	cancel()
	for scanner.Scan() {
	}
	require.NoError(t, scanner.Err())
	assert.ErrorIs(t, owner.Manager("").StartBuild(vector.BuildRequest{}), vector.ErrBuildRunning)
}

func TestSwitchDrainWithoutVectorManagersHoldsDirectBuildLockUntilShutdown(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	owner := &liveVectorServing{
		cfg:    config.Config{DataDir: dir},
		ctx:    ctx,
		cancel: cancel,
		push:   &vectorPushSource{},
	}
	t.Cleanup(func() { assert.NoError(t, owner.Close()) })

	held, err := tryAcquireNamedLock(dir, vectorsWriteLockFile)
	require.NoError(t, err)

	waiting := make(chan struct{}, 1)
	type pauseResult struct {
		release func()
		err     error
	}
	result := make(chan pauseResult, 1)
	go func() {
		release, _, err := owner.PauseBuilds(t.Context(), func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		})
		result <- pauseResult{release: release, err: err}
	}()

	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "switch drain did not wait for the direct build")
	}
	require.NoError(t, held.Close())

	var paused pauseResult
	select {
	case paused = <-result:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "switch drain did not acquire the direct build lock")
	}
	require.NoError(t, paused.err)
	require.NotNil(t, paused.release)
	_, err = tryAcquireNamedLock(dir, vectorsWriteLockFile)
	require.ErrorContains(t, err, "held by another process")

	require.NoError(t, owner.Close())
	lock, err := tryAcquireNamedLock(dir, vectorsWriteLockFile)
	require.NoError(t, err, "daemon shutdown must release the switch lock")
	require.NoError(t, lock.Close())
	paused.release()
}

func TestSharedChoiceStartsIndexing(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	dbtest.SeedSessionWithMessages(t, database, "session-one", "sample", []db.Message{dbtest.UserMsg("session-one", 0, "reuse database connections")})
	encoded := make(chan struct{}, 1)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeEmbeddingsResponse(t, w, len(request.Input), 384)
		select {
		case encoded <- struct{}{}:
		default:
		}
	}))
	defer stub.Close()
	oldInspect, oldEndpoint, oldBattery, oldInstall := inspectLocalEmbeddings, localEmbeddingEndpoint, onBattery, installLocalEmbeddings
	t.Cleanup(func() {
		inspectLocalEmbeddings, localEmbeddingEndpoint, onBattery, installLocalEmbeddings = oldInspect, oldEndpoint, oldBattery, oldInstall
	})
	inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
	localEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
		assert.True(t, opts.SkipOllama)
		return stub.URL + "/v1", nil
	}
	installLocalEmbeddings = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		return embedlocal.Installation{}, nil
	}
	onBattery = func() bool { return false }
	oldDebounce := embedDebounceInterval
	embedDebounceInterval = 10 * time.Millisecond
	t.Cleanup(func() { embedDebounceInterval = oldDebounce })
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()
	select {
	case <-encoded:
	case <-time.After(45 * time.Second):
		require.FailNow(t, "shared choice did not start indexing")
	}
	saved, err := config.LoadReadOnly()
	require.NoError(t, err)
	assert.False(t, saved.Vector.Enabled)
	owner.Manager("").Wait()
	ln, port := listenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	startTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
	writeDaemonRuntimeForTest(t, dir, "127.0.0.1", port, "test", false)
	out, err := executeCommand(newRootCommand(), "index", "embeddings", "build", "--repair-invalid")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Repair")
}

func TestSharedChoiceWithNomicRecipe(t *testing.T) {
	for _, tc := range []struct {
		name, config, installedModel string
		wantAutomatic                bool
	}{
		{"installed Nomic migrates", "", embedlocal.TextModel, true},
		{"explicit Nomic shared choice", "[vector.embeddings]\nmodel = 'nomic-embed-text'\ndimension = 768\nmax_input_chars = 4000\nmodel_context_tokens = 2048\nquery_prefix = 'search_query: '\ndocument_prefix = 'search_document: '\n", embedlocal.TextModel, true},
		{"Nomic recipe with only Granite installed", "[vector.embeddings]\ndimension = 768\n", embedlocal.Granite30MModel, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			if tc.config != "" {
				writeTestConfig(t, dir, tc.config)
			}
			require.NoError(t, embedlocal.RecordChoice())
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			old := installLocalEmbeddings
			t.Cleanup(func() { installLocalEmbeddings = old })
			installLocalEmbeddings = func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				assert.Nil(t, opts.Confirm)
				if opts.Model == tc.installedModel {
					return embedlocal.Installation{}, nil
				}
				return embedlocal.Installation{}, errors.New("model missing")
			}
			resolved, choice := resolveSharedVectorConfig(t.Context(), cfg, database)
			assert.Equal(t, tc.wantAutomatic, choice.automatic)
			assert.Equal(t, tc.wantAutomatic, resolved.Vector.Enabled)
			if tc.name == "explicit Nomic shared choice" {
				assert.Equal(t, embedlocal.TextModel, resolved.Vector.Embeddings.Model)
			}
		})
	}
}

func TestSharedChoiceRespectsSettings(t *testing.T) {
	type variant struct {
		name   string
		raw    string
		record func(context.Context) error
	}
	var variants []variant
	for _, raw := range []string{
		"[vector]\nenabled = false\n",
		"[vector.embeddings]\nmodel = 'custom'\n",
		"[vector.embeddings]\nmodel = 'custom'\ndimension = 768\n[vector.embeddings.servers.remote]\nendpoint = 'https://example.com/v1'\n",
		"[pg]\nurl = 'postgres://example.com/db'\n",
		"[clickhouse]\nurl = 'clickhouse://example.com/db'\n",
	} {
		name := strings.Split(raw, "\n")[0] + raw
		variants = append(variants,
			variant{"built-in/" + name, raw, func(context.Context) error { return embedlocal.RecordChoice() }},
			variant{"named server/" + name, raw, recordAgentsViewServer})
	}
	variants = append(variants, variant{"server for other apps", "", func(ctx context.Context) error {
		return embedlocal.RecordServer(ctx, embedlocal.Server{URL: "http://127.0.0.1:4600", Model: "shared-model", Dimensions: 4, Apps: []string{"other"}})
	}})
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			if v.raw != "" {
				writeTestConfig(t, dir, v.raw)
			}
			require.NoError(t, v.record(t.Context()))
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			old := inspectLocalEmbeddings
			t.Cleanup(func() { inspectLocalEmbeddings = old })
			inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
			owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
			require.NoError(t, err)
			defer func() { require.NoError(t, owner.Close()) }()
			assert.Nil(t, owner.Manager(""))
		})
	}
}

func recordAgentsViewServer(ctx context.Context) error {
	return embedlocal.RecordServer(ctx, embedlocal.Server{URL: "http://127.0.0.1:4600", Model: "shared-model", Dimensions: 4, Apps: []string{sharedServerApp}})
}

func TestSharedServerStartsIndexing(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	dbtest.SeedSessionWithMessages(t, database, "session-one", "sample", []db.Message{dbtest.UserMsg("session-one", 0, "reuse database connections")})
	encoded := make(chan string, 1)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model      string   `json:"model"`
			Dimensions int      `json:"dimensions"`
			Input      []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// A server like text-embedding-3-small returns its default size without this.
		assert.Equal(t, 4, request.Dimensions)
		writeEmbeddingsResponse(t, w, len(request.Input), 4)
		select {
		case encoded <- request.Model:
		default:
		}
	}))
	defer stub.Close()
	require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{URL: stub.URL + "/v1", Model: "shared-model", Dimensions: 4, Apps: []string{"other", sharedServerApp}}))
	oldInspect, oldEndpoint, oldBattery := inspectLocalEmbeddings, localEmbeddingEndpoint, onBattery
	t.Cleanup(func() {
		inspectLocalEmbeddings, localEmbeddingEndpoint, onBattery = oldInspect, oldEndpoint, oldBattery
	})
	inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		return embedlocal.Status{}, errors.New("named server must not look for the built-in server")
	}
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) {
		return "", errors.New("named server must not look for the built-in server")
	}
	onBattery = func() bool { return false }
	// An index built with another model is replaced, not reused.
	buildTestVectorsDB(t, cfg)
	oldDebounce := embedDebounceInterval
	embedDebounceInterval = 10 * time.Millisecond
	t.Cleanup(func() { embedDebounceInterval = oldDebounce })
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()
	select {
	case model := <-encoded:
		assert.Equal(t, "shared-model", model)
	case <-time.After(45 * time.Second):
		require.FailNow(t, "shared server did not start indexing")
	}
	// The first request may be the startup check, so wait for the build.
	want := map[string]string{"fake-model": "retired", "shared-model": "active"}
	states := func() map[string]string {
		owner.serving.manager.Wait()
		generations, err := owner.serving.manager.Generations(t.Context())
		if err != nil {
			return nil
		}
		states := map[string]string{}
		for _, generation := range generations {
			states[generation.Model] = generation.State
		}
		return states
	}
	assert.Eventually(t, func() bool { return maps.Equal(want, states()) }, 45*time.Second, 50*time.Millisecond)
	assert.Equal(t, want, states())
	ln, port := listenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	ts := startTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
	var result vector.BuildStatus
	require.NoError(t, json.Unmarshal(embeddingRequest(t, ts.Client(), ts.URL, "GET", "/api/v1/embeddings/status", "application/json", strings.NewReader(""), 200), &result))
	require.NotNil(t, result.Setup)
	assert.Equal(t, strings.TrimPrefix(stub.URL, "http://"), result.Setup.Server)
}

func TestUnreadableSharedServerFallsBackToBuiltInChoice(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	shared, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	// A newer writer's field may narrow who can use the server.
	raw := `{"url":"http://127.0.0.1:4600","model":"m","dimensions":4,"apps":["agentsview"],"newer":true}`
	require.NoError(t, os.WriteFile(filepath.Join(shared, "search-by-meaning-server.json"), []byte(raw), 0o600))
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	old := installLocalEmbeddings
	t.Cleanup(func() { installLocalEmbeddings = old })
	installLocalEmbeddings = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		return embedlocal.Installation{}, nil
	}
	resolved, choice := resolveSharedVectorConfig(t.Context(), cfg, database)
	assert.True(t, choice.automatic, "the built-in choice still applies")
	assert.False(t, choice.server)
	_, server, err := resolved.Vector.Embeddings.Server("")
	require.NoError(t, err)
	assert.Empty(t, server.Endpoint, "the unreadable server stays off")
}

func TestSharedServerStatusNamesOllamaPort(t *testing.T) {
	setTestHome(t, t.TempDir())
	testDataDir(t)
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	owner := &liveVectorServing{cfg: cfg}
	server := embedlocal.Server{URL: "http://127.0.0.1:11434/v1", Model: "shared-model", Dimensions: 4, Apps: []string{sharedServerApp}}
	require.NoError(t, embedlocal.RecordServer(t.Context(), server))
	status, err := owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "configured", status.Provider)
	assert.Equal(t, "127.0.0.1:11434", status.Server)
	server, _, err = embedlocal.ReadServer()
	require.NoError(t, err)
	server.URL = "http://127.0.0.1:12345/v1"
	require.NoError(t, embedlocal.RecordServer(t.Context(), server))
	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:12345", status.Server)
}

func TestSharedServerChoosesDimensionsFieldOnce(t *testing.T) {
	type stubState struct {
		rejectField atomic.Bool
		dropPlain   atomic.Bool
		size        atomic.Int64
		withField   atomic.Int64
	}
	resolve := func(t *testing.T, recorded int, state *stubState) config.VectorEmbeddingsConfig {
		t.Helper()
		setTestHome(t, t.TempDir())
		dir := testDataDir(t)
		stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				Dimensions int      `json:"dimensions"`
				Input      []string `json:"input"`
			}
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if request.Dimensions != 0 {
				state.withField.Add(1)
				if state.rejectField.Load() {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"this model does not support matryoshka representation","type":"BadRequestError"}}`))
					return
				}
			}
			if state.dropPlain.Load() {
				conn, _, err := http.NewResponseController(w).Hijack()
				if assert.NoError(t, err) {
					_ = conn.Close()
				}
				return
			}
			writeEmbeddingsResponse(t, w, len(request.Input), int(state.size.Load()))
		}))
		t.Cleanup(stub.Close)
		require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{URL: stub.URL + "/v1", Model: "shared-model", Dimensions: recorded, Apps: []string{sharedServerApp}}))
		cfg, err := config.LoadReadOnly()
		require.NoError(t, err)
		database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
		resolved, shared := resolveSharedVectorConfig(t.Context(), cfg, database)
		require.True(t, shared.automatic)
		return resolved.Vector.Embeddings
	}
	encode := func(t *testing.T, c config.VectorEmbeddingsConfig) (error, error) {
		t.Helper()
		query, err := newVectorQueryEncoder(c, "")
		require.NoError(t, err)
		document, err := newVectorDocumentEncoder(c, "")
		require.NoError(t, err)
		_, queryErr := query.Encode(t.Context(), []string{"alpha"})
		_, documentErr := document.Encode(t.Context(), []string{"beta"})
		return queryErr, documentErr
	}

	t.Run("server rejects the field", func(t *testing.T) {
		state := &stubState{}
		state.rejectField.Store(true)
		state.size.Store(4)
		embeddings := resolve(t, 4, state)
		assert.False(t, embeddings.RequestDimensions)
		probes := state.withField.Load()
		queryErr, documentErr := encode(t, embeddings)
		require.NoError(t, queryErr)
		require.NoError(t, documentErr)
		assert.Equal(t, probes, state.withField.Load(), "builds and searches leave the field off")
	})

	t.Run("server starts rejecting the field later", func(t *testing.T) {
		state := &stubState{}
		state.size.Store(4)
		embeddings := resolve(t, 4, state)
		require.True(t, embeddings.RequestDimensions)
		queryErr, documentErr := encode(t, embeddings)
		require.NoError(t, queryErr)
		require.NoError(t, documentErr)
		state.rejectField.Store(true)
		queryErr, documentErr = encode(t, embeddings)
		require.Error(t, queryErr, "a generation must not switch requests partway")
		require.Error(t, documentErr, "a generation must not switch requests partway")
	})

	// Only a plain request that works turns the field off.
	t.Run("plain request loses its connection", func(t *testing.T) {
		state := &stubState{}
		state.rejectField.Store(true)
		state.dropPlain.Store(true)
		state.size.Store(4)
		assert.True(t, resolve(t, 4, state).RequestDimensions)
	})
	// A wrong-sized plain answer goes without the field, so the size error
	// reaches the user and the shared setting can be corrected.
	t.Run("plain request returns the wrong size", func(t *testing.T) {
		state := &stubState{}
		state.rejectField.Store(true)
		state.size.Store(4)
		embeddings := resolve(t, 2, state)
		assert.False(t, embeddings.RequestDimensions)
		queryErr, documentErr := encode(t, embeddings)
		require.ErrorContains(t, queryErr, "has 4 dimensions, expected 2")
		require.ErrorContains(t, documentErr, "has 4 dimensions, expected 2")
	})
}

func TestDirectSearchAndBuildUseSharedServer(t *testing.T) {
	t.Run("accepts dimensions", func(t *testing.T) { testDirectSharedServer(t, false) })
	t.Run("rejects dimensions", func(t *testing.T) { testDirectSharedServer(t, true) })
}

func testDirectSharedServer(t *testing.T, rejectDimensions bool) {
	t.Helper()
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	writeTestConfig(t, dir, "[vector]\nenabled = true\n")
	seedEmbeddableArchive(t, dir)
	var requests atomic.Int64
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var req struct {
			Dimensions int      `json:"dimensions"`
			Input      []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) || rejectDimensions && req.Dimensions != 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeEmbeddingsResponse(t, w, len(req.Input), 4)
	}))
	t.Cleanup(stub.Close)
	require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{URL: stub.URL + "/v1", Model: "shared-model", Dimensions: 4, Apps: []string{sharedServerApp}}))
	oldEndpoint, oldInstall := localEmbeddingEndpoint, installLocalEmbeddings
	t.Cleanup(func() { localEmbeddingEndpoint, installLocalEmbeddings = oldEndpoint, oldInstall })
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) {
		return "", embedlocal.ErrNotFound
	}
	installLocalEmbeddings = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		return embedlocal.Installation{}, errors.New("built-in model download unavailable")
	}
	checkDirectSharedSearch(t, dir, &requests)
	require.NoError(t, runEmbeddingsBuild(t.Context(), io.Discard, strings.NewReader(""), EmbeddingsBuildOptions{}))
}

func checkDirectSharedSearch(t *testing.T, dir string, requests *atomic.Int64) {
	t.Helper()
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	err = runDirectBuild(t.Context(), io.Discard, owner.serving.manager, vector.BuildRequest{})
	require.NoError(t, owner.Close())
	require.NoError(t, err)

	before := requests.Load()
	closeSearch := installDirectVectorSearcher(t.Context(), cfg, database)
	assert.Equal(t, before, requests.Load(), "installing search must not probe the server")
	require.NotNil(t, closeSearch)
	result, err := database.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "greeting", Mode: "semantic", IncludeOneShot: true, Limit: 5})
	require.NoError(t, closeSearch())
	if assert.NoError(t, err) {
		assert.NotEmpty(t, result.Matches)
	}
}

func TestSharedServerSurvivesFailedStart(t *testing.T) {
	previousTimeout := vectorsWriteLockRetryTimeout
	vectorsWriteLockRetryTimeout = 500 * time.Millisecond
	t.Cleanup(func() { vectorsWriteLockRetryTimeout = previousTimeout })
	cases := []struct {
		name string
		// start blocks the first start, returns the owner, and returns a
		// function that clears the block.
		start func(t *testing.T, dir string, cfg config.Config, database *db.DB) (*liveVectorServing, func())
		check func(t *testing.T, owner *liveVectorServing, status server.EmbeddingsSetupStatus)
	}{
		{
			name: "write lock held",
			start: func(t *testing.T, dir string, cfg config.Config, database *db.DB) (*liveVectorServing, func()) {
				t.Helper()
				held, err := tryAcquireNamedLock(dir, vectorsWriteLockFile)
				require.NoError(t, err)
				owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
				require.NoError(t, err)
				require.Nil(t, owner.Manager(""))
				return owner, func() { require.NoError(t, held.Close()) }
			},
			check: func(t *testing.T, owner *liveVectorServing, status server.EmbeddingsSetupStatus) {
				t.Helper()
				assert.Equal(t, "configured", status.Provider)
				assert.Equal(t, "turn-on", status.Action)
				list := func(app string) {
					named, _, err := embedlocal.ReadServer()
					require.NoError(t, err)
					named.Apps = []string{app}
					require.NoError(t, embedlocal.RecordServer(t.Context(), named))
				}
				list("other")
				status, err := owner.SetupStatus(t.Context())
				require.NoError(t, err)
				assert.Empty(t, status.Server)
				assert.Equal(t, "built-in", status.Provider)
				list(sharedServerApp)
			},
		},
		{
			name: "index can't open",
			start: func(t *testing.T, dir string, cfg config.Config, database *db.DB) (*liveVectorServing, func()) {
				t.Helper()
				// A directory where the index file belongs makes opening it fail.
				blocker := filepath.Join(dir, "vectors.db")
				require.NoError(t, os.MkdirAll(filepath.Join(blocker, "x"), 0o700))
				owner, err := newDeferredLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
				require.NoError(t, err)
				owner.Start()
				owner.waitStartup()
				return owner, func() { require.NoError(t, os.RemoveAll(blocker)) }
			},
			check: func(t *testing.T, _ *liveVectorServing, status server.EmbeddingsSetupStatus) {
				t.Helper()
				assert.NotEmpty(t, status.Error)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Input []string `json:"input"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				writeEmbeddingsResponse(t, w, len(request.Input), 4)
			}))
			defer stub.Close()
			require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{URL: stub.URL + "/v1", Model: "shared-model", Dimensions: 4, Apps: []string{sharedServerApp}}))
			host := strings.TrimPrefix(stub.URL, "http://")
			oldInspect, oldBattery := inspectLocalEmbeddings, onBattery
			t.Cleanup(func() { inspectLocalEmbeddings, onBattery = oldInspect, oldBattery })
			inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
			onBattery = func() bool { return false }
			owner, unblock := tc.start(t, dir, cfg, database)
			defer func() { require.NoError(t, owner.Close()) }()
			status, err := owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.Equal(t, host, status.Server)
			tc.check(t, owner, status)
			unblock()
			require.NoError(t, owner.Setup(0))
			<-owner.done
			status, err = owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.Empty(t, status.Error)
			assert.Empty(t, status.Action)
			assert.Equal(t, host, status.Server)
			assert.Equal(t, "shared-model", owner.cfg.Vector.Embeddings.Model)
			assert.NotNil(t, owner.Manager(""))
			saved, err := config.LoadReadOnly()
			require.NoError(t, err)
			assert.True(t, saved.Vector.Enabled)
			raw, err := os.ReadFile(filepath.Join(dir, "config.toml"))
			require.NoError(t, err)
			assert.NotContains(t, string(raw), "shared-model")
			assert.NotContains(t, string(raw), host)
		})
	}
}

func TestSharedChoiceExpandsIndexPath(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	writeTestConfig(t, dir, "[vector]\ndb_path = '~/vectors.db'\n")
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	candidate, eligible, err := cfg.SharedVectorSetup(nil, false)
	require.NoError(t, err)
	require.True(t, eligible)
	assert.Equal(t, filepath.Join(os.Getenv("HOME"), "vectors.db"), candidate.Vector.DBPath)
}

func TestTurnOffAfterFailedStart(t *testing.T) {
	for _, source := range []string{"shared built-in", "Turn on"} {
		t.Run(source, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			if source == "shared built-in" {
				require.NoError(t, embedlocal.RecordChoice())
				oldInspect, oldInstall := inspectLocalEmbeddings, installLocalEmbeddings
				t.Cleanup(func() { inspectLocalEmbeddings, installLocalEmbeddings = oldInspect, oldInstall })
				inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
				installLocalEmbeddings = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
					return embedlocal.Installation{}, nil
				}
			} else {
				writeEmbeddingsTestConfig(t, dir, newEmbeddingsStubServer(t, 3).URL+"/v1")
			}
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			index := filepath.Join(dir, "vectors.db")
			if source != "Turn on" {
				require.NoError(t, os.Mkdir(index, 0o700))
			}
			owner, err := newDeferredLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, owner.Close()) })
			owner.Start()
			owner.waitStartup()
			if source == "Turn on" {
				require.NoError(t, owner.TurnOff(t.Context()))
				require.NoError(t, os.Remove(index))
				require.NoError(t, os.Mkdir(index, 0o700))
				require.NoError(t, owner.Setup(0))
				<-owner.done
			}
			status, err := owner.SetupStatus(t.Context())
			require.NoError(t, err)
			require.NotEmpty(t, status.Error)
			require.True(t, status.CanTurnOff)
			require.NoError(t, owner.TurnOff(t.Context()))
			raw, err := os.ReadFile(filepath.Join(dir, "config.toml"))
			require.NoError(t, err)
			assert.Contains(t, string(raw), "enabled = false")
			assert.Empty(t, owner.UnavailableReason())
			status, err = owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.Empty(t, status.Error)
			assert.False(t, status.Enabled)
			_, err = database.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "connections", Mode: "semantic"})
			assert.Equal(t, db.ErrSemanticUnavailable, err)
		})
	}
}

func TestTurnOffSaveFailureKeepsSearchOn(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dir, newEmbeddingsStubServer(t, 3).URL+"/v1")
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, owner.Close()) })
	writeTestConfig(t, dir, "[vector\n")
	err = owner.TurnOff(t.Context())
	require.ErrorIs(t, err, vector.ErrInvalidBuildRequest)
	require.ErrorIs(t, err, config.ErrInvalidVectorSetup)
	assert.True(t, database.HasSemantic())
	assert.NotNil(t, owner.Manager(""))
}

func TestTurnOnFollowsLaterServerOnRestart(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	oldInspect, oldEndpoint := inspectLocalEmbeddings, localEmbeddingEndpoint
	t.Cleanup(func() { inspectLocalEmbeddings, localEmbeddingEndpoint = oldInspect, oldEndpoint })
	local := newEmbeddingsStubServer(t, 384)
	inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return local.URL + "/v1", nil }
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	require.NoError(t, owner.Setup(0))
	<-owner.done
	require.NoError(t, owner.Close())
	require.Empty(t, owner.setup.Error)
	stub := newEmbeddingsStubServer(t, 4)
	require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{URL: stub.URL + "/v1", Model: "shared-model", Dimensions: 4, Apps: []string{sharedServerApp}}))
	saved, err := config.LoadReadOnly()
	require.NoError(t, err)
	require.True(t, saved.Vector.Enabled)
	restarted, err := newLiveVectorServing(t.Context(), saved, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, restarted.Close()) })
	status, err := restarted.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.Equal(t, strings.TrimPrefix(stub.URL, "http://"), status.Server)
}

func TestTurnOnKeepsProvider(t *testing.T) {
	for _, target := range []string{"own server", "replica"} {
		t.Run(target, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			stub := newEmbeddingsStubServer(t, 3)
			if target == "own server" {
				writeEmbeddingsTestConfig(t, dir, stub.URL+"/v1")
			} else {
				writeTestConfig(t, dir, "[pg]\nurl = 'postgres://example.com/db'\n")
				oldInspect, oldEndpoint := inspectLocalEmbeddings, localEmbeddingEndpoint
				t.Cleanup(func() { inspectLocalEmbeddings, localEmbeddingEndpoint = oldInspect, oldEndpoint })
				inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
				localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return stub.URL + "/v1", nil }
			}
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, owner.Close()) })
			require.NoError(t, recordAgentsViewServer(t.Context()))
			require.NoError(t, owner.TurnOff(t.Context()))
			status, err := owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.Empty(t, status.Server)
			require.NoError(t, owner.Setup(0))
			<-owner.done
			require.Empty(t, owner.setup.Error)
			assert.NotEqual(t, "shared-model", owner.cfg.Vector.Embeddings.Model)
			saved, err := config.LoadReadOnly()
			require.NoError(t, err)
			assert.True(t, saved.Vector.Enabled)
		})
	}
}

func TestTurnOffDuringIndexing(t *testing.T) {
	for _, source := range []string{"API", "scheduler"} {
		t.Run(source, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			oldBattery, oldDebounce := onBattery, embedDebounceInterval
			onBattery = func() bool { return false }
			embedDebounceInterval = 10 * time.Millisecond
			t.Cleanup(func() { onBattery, embedDebounceInterval = oldBattery, oldDebounce })
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			seed := func(id string) {
				dbtest.SeedSessionWithMessages(t, database, id, "sample", []db.Message{dbtest.UserMsg(id, 0, id+" database connections")})
			}
			seed("first")
			started, unblock := make(chan struct{}), make(chan struct{})
			queryStarted := make(chan struct{})
			resume := sync.OnceFunc(func() { close(unblock) })
			var seenFirst, seenSecond atomic.Int64
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Input []string `json:"input"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				for _, input := range req.Input {
					if strings.Contains(input, "pending query") {
						close(queryStarted)
						<-unblock
					}
					if strings.Contains(input, "first database") {
						seenFirst.Add(1)
					}
					if strings.Contains(input, "second database") && seenSecond.Add(1) == 1 {
						close(started)
						<-unblock
						return
					}
				}
				writeEmbeddingsResponse(t, w, len(req.Input), 4)
			}))
			t.Cleanup(stub.Close)
			t.Cleanup(resume)
			open := func() (*liveVectorServing, func()) {
				cfg, err := config.LoadReadOnly()
				require.NoError(t, err)
				owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
				require.NoError(t, err)
				closeOwner := sync.OnceFunc(func() { assert.NoError(t, owner.Close()) })
				t.Cleanup(closeOwner)
				return owner, closeOwner
			}
			turnOn := func(owner *liveVectorServing) vector.GenerationInfo {
				require.NoError(t, owner.Setup(0))
				<-owner.done
				require.Empty(t, owner.setup.Error)
				manager := owner.Manager("")
				require.NotNil(t, manager)
				manager.Wait()
				gens, err := manager.Generations(t.Context())
				require.NoError(t, err)
				require.Len(t, gens, 1)
				return gens[0]
			}
			writeTestConfig(t, dir, "[vector]\nenabled = true\n")
			owner, closeOwner := open()
			require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{URL: stub.URL + "/v1", Model: "shared-model", Dimensions: 4, Apps: []string{sharedServerApp}}))
			require.NoError(t, owner.TurnOff(t.Context()))
			status, err := owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.False(t, status.CanTurnOff)
			assert.Equal(t, strings.TrimPrefix(stub.URL, "http://"), status.Server)
			first := turnOn(owner)
			require.EqualValues(t, 1, first.Embedded)
			assert.Equal(t, "shared-model", first.Model)
			saved, err := config.LoadReadOnly()
			require.NoError(t, err)
			assert.NoError(t, requireVectorEnabled(saved))
			ln, port := listenLoopback(t)
			cfg := owner.cfg
			cfg.Host, cfg.Port = "127.0.0.1", port
			ts := startTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
			request := func(method, path, body string, want int) []byte {
				return embeddingRequest(t, ts.Client(), ts.URL, method, path, "application/json", strings.NewReader(body), want)
			}
			queryDone := make(chan error, 1)
			go func() {
				_, err := database.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "pending query", Mode: "semantic"})
				queryDone <- err
			}()
			select {
			case <-queryStarted:
			case err := <-queryDone:
				require.FailNow(t, "query did not reach the server", "%v", err)
			case <-time.After(15 * time.Second):
				require.FailNow(t, "query did not reach the server")
			}
			seed("second")
			if source == "API" {
				request("POST", "/api/v1/embeddings/build", "{}", 202)
			} else {
				owner.Notify(false)
			}
			select {
			case <-started:
			case <-time.After(15 * time.Second):
				require.FailNow(t, "second build did not reach the server")
			}
			status, err = owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.True(t, status.CanTurnOff)
			// Keep the server blocked until DELETE returns, even if the client disconnects.
			request("DELETE", "/api/v1/embeddings/setup", "", 204)
			resume()
			require.ErrorIs(t, <-queryDone, db.ErrSemanticUnavailable)
			request("DELETE", "/api/v1/embeddings/setup", "", 204)
			const search = "/api/v1/search/content?pattern=connections&include_one_shot=true&mode="
			request("GET", search+"semantic", "", 501)
			result := request("GET", search+"hybrid&allow_keyword_fallback=true", "", 200)
			assert.Contains(t, string(result), "off or not set up")
			assert.Contains(t, string(result), "second database")
			assert.EqualValues(t, 1, seenSecond.Load())
			closeOwner()
			restarted, _ := open()
			require.Nil(t, restarted.Manager(""))
			next := turnOn(restarted)
			assert.Equal(t, first.ID, next.ID)
			assert.EqualValues(t, 2, next.Embedded)
			assert.EqualValues(t, 1, seenFirst.Load())
			assert.EqualValues(t, 2, seenSecond.Load())
		})
	}
}

func TestLiveEmbeddingsSetup(t *testing.T) {
	oldInspect, oldEndpoint, oldInstall := inspectLocalEmbeddings, localEmbeddingEndpoint, installLocalEmbeddings
	oldOnBattery := onBattery
	onBattery = func() bool { return false }
	t.Cleanup(func() {
		inspectLocalEmbeddings, localEmbeddingEndpoint, installLocalEmbeddings = oldInspect, oldEndpoint, oldInstall
		onBattery = oldOnBattery
	})
	for _, recipe := range []string{"fresh", "automatic", "nomic", "changed-provider", "implicit-nomic", "implicit-nomic-installed"} {
		t.Run(recipe, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			dbtest.SeedSessionWithMessages(t, database, "session-one", "sample", []db.Message{dbtest.UserMsg("session-one", 0, "reuse database connections")})
			building, resume := make(chan struct{}), make(chan struct{})
			resumeBuild := sync.OnceFunc(func() { close(resume) })
			defer resumeBuild()
			var encoded, installs atomic.Int64
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/ps" {
					http.NotFound(w, r)
					return
				}
				var request struct {
					Model string   `json:"model"`
					Input []string `json:"input"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				dimension := 768
				if recipe == "fresh" || recipe == "automatic" || recipe == "changed-provider" {
					dimension = 384
				}
				if recipe == "fresh" && encoded.Load() == 0 {
					close(building)
					select {
					case <-resume:
					case <-r.Context().Done():
						return
					}
				}
				encoded.Add(int64(len(request.Input)))
				writeEmbeddingsResponse(t, w, len(request.Input), dimension)
			}))
			defer stub.Close()
			cfg, err := config.Default()
			require.NoError(t, err)
			if recipe == "nomic" {
				shared, err := embedlocal.DefaultDir()
				require.NoError(t, err)
				require.NoError(t, os.MkdirAll(filepath.Dir(shared), 0o700))
				require.NoError(t, os.WriteFile(shared, []byte("unusable built-in installation"), 0o600))
			}
			cfg.DataDir, cfg.DBPath = dir, filepath.Join(dir, "sessions.db")
			raw := map[string]string{
				"changed-provider":         "[vector]\nenabled = false\n[vector.embeddings]\nmodel = 'nomic-embed-text'\ndimension = 768\n[vector.embeddings.servers.local]\nendpoint = '" + stub.URL + "/v1'\n",
				"implicit-nomic":           "[vector]\nenabled = false\n[vector.embeddings]\ndimension = 768\n",
				"implicit-nomic-installed": "[vector]\nenabled = false\n[vector.embeddings]\ndimension = 768\n",
				"nomic":                    "[vector]\nenabled = false\n[vector.embeddings]\nmodel = 'nomic-embed-text:v1.5'\ndimension = 768\n[vector.embeddings.servers.local]\nendpoint = '" + stub.URL + "/v1'\nollama_cpu_fallback = true\n",
			}[recipe]
			if raw != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(raw), 0o600))
				cfg, err = config.LoadReadOnly()
				require.NoError(t, err)
			}
			var installed atomic.Bool
			installed.Store(recipe == "implicit-nomic-installed")
			implicitNomic := strings.HasPrefix(recipe, "implicit-nomic")
			inspected, installedModels := make(chan string, 20), make(chan string, 20)
			inspectLocalEmbeddings = func(ctx context.Context, opts embedlocal.Options) (embedlocal.Status, error) {
				if implicitNomic {
					select {
					case inspected <- opts.Model:
					default:
					}
				}
				if recipe == "nomic" {
					return embedlocal.Inspect(ctx, opts)
				}
				if recipe == "automatic" && !opts.SkipOllama {
					return embedlocal.Status{OllamaAvailable: true, DownloadBytes: 295_000_000}, nil
				}
				if installed.Load() {
					return embedlocal.Status{}, nil
				}
				return embedlocal.Status{DownloadBytes: 295_000_000}, nil
			}
			localEmbeddingEndpoint = func(ctx context.Context, opts embedlocal.Options) (string, error) {
				if implicitNomic {
					assert.Equal(t, embedlocal.TextModel, opts.Model)
				}
				if recipe == "automatic" && !opts.SkipOllama {
					return stub.URL + "/v1", nil
				}
				if !installed.Load() {
					return "", embedlocal.ErrNotFound
				}
				return stub.URL + "/v1", nil
			}
			installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				if opts.Confirm == nil {
					if installed.Load() && opts.Model == embedlocal.Granite30MModel {
						return embedlocal.Installation{DataDir: opts.DataDir, Executable: "fixture"}, nil
					}
					return embedlocal.Installation{}, errors.New("model missing")
				}
				approved, err := opts.Confirm(ctx, 295_000_000)
				if err != nil {
					return embedlocal.Installation{}, err
				}
				if !approved {
					return embedlocal.Installation{}, errors.New("download was not approved")
				}

				installs.Add(1)
				if recipe == "changed-provider" {
					assert.Equal(t, embedlocal.Granite30MModel, opts.Model)
				}
				if implicitNomic {
					installedModels <- opts.Model
				}
				opts.Progress(100, 295_000_000)
				if recipe == "fresh" {
					// Simulate a file edit while the approved download is in progress.
					if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[vector]\ninclude_automated = true\n"), 0o600); err != nil {
						return embedlocal.Installation{}, err
					}
				}
				installed.Store(true)
				return embedlocal.Installation{DataDir: opts.DataDir, Executable: "fixture"}, nil
			}
			var idleFired atomic.Bool
			var idle *server.IdleTracker
			if recipe == "fresh" {
				oldDebounce := embedDebounceInterval
				embedDebounceInterval = 10 * time.Millisecond
				t.Cleanup(func() { embedDebounceInterval = oldDebounce })
				idle = server.NewIdleTracker(time.Second, func() { idleFired.Store(true) })
			}
			owner, err := newLiveVectorServing(t.Context(), cfg, database, idle, config.LoadReadOnly)
			require.NoError(t, err)
			defer func() { require.NoError(t, owner.Close()) }()
			ln, port := listenLoopback(t)
			cfg.Host, cfg.Port = "127.0.0.1", port
			options := append(owner.ServerOptions(), server.WithBaseContext(t.Context()))
			ts := startTestServer(t, ln, server.New(cfg, database, nil, options...).Handler())
			request := func(method, path, body string, wantStatus int) []byte {
				return embeddingRequest(t, ts.Client(), ts.URL, method, path, "application/json", strings.NewReader(body), wantStatus)
			}
			status := func() vector.BuildStatus {
				var result vector.BuildStatus
				require.NoError(t, json.Unmarshal(request("GET", "/api/v1/embeddings/status", "", 200), &result))
				return result
			}
			initial := status()
			require.NotNil(t, initial.Setup)
			assert.False(t, initial.Setup.Enabled)
			assert.Equal(t, "turn-on", initial.Setup.Action)
			assert.Zero(t, installs.Load())
			// The row discloses a download only for the built-in provider.
			var shown int64
			if initial.Setup.Provider == "built-in" {
				shown = initial.Setup.MissingBytes
			}
			if recipe == "changed-provider" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[vector]\nenabled = false\n"), 0o600))
			}
			request("POST", "/api/v1/embeddings/setup", fmt.Sprintf(`{"approved_bytes":%d}`, shown), 202)
			if recipe == "fresh" {
				<-building
				<-owner.done
				require.True(t, status().Running)
				idleCtx, stopIdle := context.WithCancel(t.Context())
				go idle.Run(idleCtx)
				require.Never(t, idleFired.Load, 2*time.Second, 25*time.Millisecond)
				stopIdle()
				resumeBuild()
			}
			awaitBuild := func() vector.BuildStatus {
				var result vector.BuildStatus
				require.Eventually(t, func() bool {
					result = status()
					return result.Setup != nil && !result.Setup.Busy && !result.Running && (result.LastResult != nil || result.Setup.Error != "" || result.LastError != "")
				}, 10*time.Second, 10*time.Millisecond)
				require.Empty(t, result.Setup.Error)
				require.Empty(t, result.LastError)
				require.NotNil(t, result.LastResult)
				return result
			}
			awaitBuild()
			if recipe == "fresh" || recipe == "automatic" {
				chosen, err := embedlocal.ChoiceRecorded()
				require.NoError(t, err)
				assert.Equal(t, recipe == "fresh", chosen)
			}
			assert.True(t, status().Setup.CanTurnOff)
			assert.Empty(t, status().Setup.Action)
			assert.Equal(t, recipe == "fresh" || recipe == "changed-provider" || recipe == "implicit-nomic", installs.Load() > 0)
			if implicitNomic {
				saved, err := config.LoadReadOnly()
				require.NoError(t, err)
				assert.True(t, saved.Vector.Enabled)
				assert.Equal(t, embedlocal.TextModel, saved.Vector.Embeddings.Model)
				assert.Equal(t, embedlocal.TextModel, <-inspected)
				if recipe == "implicit-nomic" {
					assert.Equal(t, embedlocal.TextModel, <-installedModels)
					assert.EqualValues(t, 295_000_000, initial.Setup.MissingBytes)
				} else {
					assert.Zero(t, initial.Setup.MissingBytes)
				}
			}
			if recipe == "fresh" {
				var result db.ContentSearchPage
				require.NoError(t, json.Unmarshal(request("GET", "/api/v1/search/content?pattern=connections&mode=semantic&include_one_shot=true", "", 200), &result))
				require.NotEmpty(t, result.Matches)
				assert.Equal(t, "session-one", result.Matches[0].SessionID)
				dbtest.SeedSessionWithMessages(t, database, "automated", "sample", []db.Message{dbtest.UserMsg("automated", 0, "automated connections")}, func(s *db.Session) { s.IsAutomated = true })
				request("POST", "/api/v1/embeddings/build", `{"full_rebuild":true}`, 202)
				awaitBuild()
				generations, err := owner.serving.manager.Generations(t.Context())
				require.NoError(t, err)
				assert.EqualValues(t, 2, generations[0].Embedded)
				before := status().BuildID
				request("DELETE", "/api/v1/sessions/session-one", "", 204)
				require.Eventually(t, func() bool { return status().BuildID > before }, 5*time.Second, 10*time.Millisecond,
					"DELETE must queue the scheduler created by the setup reload")
			}
		})
	}
}

func TestLiveEmbeddingsSetupStatusAndExportDuringWriteLockRetry(t *testing.T) {
	previousTimeout := vectorsWriteLockRetryTimeout
	vectorsWriteLockRetryTimeout = 500 * time.Millisecond
	t.Cleanup(func() { vectorsWriteLockRetryTimeout = previousTimeout })
	oldInspect, oldEndpoint := inspectLocalEmbeddings, localEmbeddingEndpoint
	t.Cleanup(func() {
		inspectLocalEmbeddings, localEmbeddingEndpoint = oldInspect, oldEndpoint
	})
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[vector]\nenabled = false\n"), 0o600))
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	buildTestVectorsDB(t, cfg)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	held, err := tryAcquireNamedLock(dir, vectorsWriteLockFile)
	require.NoError(t, err)
	releaseHeld := sync.OnceFunc(func() { require.NoError(t, held.Close()) })
	defer releaseHeld()
	var inspections atomic.Int64
	reloaded := make(chan struct{})
	inspectedReload := make(chan struct{})
	notifyInspectedReload := sync.OnceFunc(func() { close(inspectedReload) })
	inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		inspections.Add(1)
		select {
		case <-reloaded:
			notifyInspectedReload()
		default:
		}
		return embedlocal.Status{OllamaAvailable: true}, nil
	}
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "http://127.0.0.1:1/v1", nil }
	notifyReload := sync.OnceFunc(func() { close(reloaded) })
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, func() (config.Config, error) {
		cfg, err := config.LoadReadOnly()
		notifyReload()
		return cfg, err
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()
	ln, port := listenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	ts := startTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
	embeddingRequest(t, ts.Client(), ts.URL, "POST", "/api/v1/embeddings/setup", "application/json", strings.NewReader(`{}`), 202)
	// Activation probes the model after reloading config. Wait for that probe
	// so it cannot change the count while we check that status adds no probes.
	<-inspectedReload
	before := inspections.Load()
	status, err := owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.True(t, status.Busy)
	assert.Equal(t, before, inspections.Load(), "setup progress must not probe Ollama")
	<-owner.done
	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.Busy)
	assert.Equal(t, "turn-on", status.Action)
	assert.Equal(t, "Another process may be using search. Close it and retry.", status.Error)
	saved, err := config.LoadReadOnly()
	require.NoError(t, err)
	require.True(t, saved.Vector.Enabled)
	export, ok, err := owner.push.BeginExport(t.Context(), nil)
	require.NoError(t, err)
	require.True(t, ok, "push must see the generation built by the process holding the write lock")
	hashes, err := export.SessionDocHashes(t.Context(), nil)
	require.NoError(t, err)
	assert.Contains(t, hashes, "session-1")
	require.NoError(t, export.Close())

	movedPath := filepath.Join(t.TempDir(), "moved.db")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), fmt.Appendf(nil, "[vector]\nenabled = true\ndb_path = %q\n", movedPath), 0o600))
	releaseHeld()
	writeDaemonRuntimeForTest(t, dir, "127.0.0.1", port, "test", false)
	var out strings.Builder
	require.NoError(t, runEmbeddingsBuild(t.Context(), &out, strings.NewReader("yes\n"), EmbeddingsBuildOptions{}))
	assert.NotContains(t, out.String(), "[y/N]")
	setup, err := owner.SetupStatus(t.Context())
	require.NoError(t, err)
	require.Empty(t, setup.Error)
	require.Empty(t, setup.Action)
	// An empty build can activate before setup returns; inspect its completed export.
	owner.serving.manager.Wait()
	next, ok, err := owner.push.BeginExport(t.Context(), nil)
	require.NoError(t, err)
	require.True(t, ok, "the empty build must publish an exportable generation")
	defer func() { require.NoError(t, next.Close()) }()
	hashes, err = next.SessionDocHashes(t.Context(), nil)
	require.NoError(t, err)
	assert.Empty(t, hashes, "the reloaded index must not export the previous index's sessions")
}

func TestLiveEmbeddingsSetupProgress(t *testing.T) {
	oldInspect, oldEndpoint, oldInstall := inspectLocalEmbeddings, localEmbeddingEndpoint, installLocalEmbeddings
	t.Cleanup(func() {
		inspectLocalEmbeddings, localEmbeddingEndpoint, installLocalEmbeddings = oldInspect, oldEndpoint, oldInstall
	})
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		return embedlocal.Status{DownloadBytes: 1000}, nil
	}
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
	started := make(chan struct{})
	installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		opts.Progress(100, 1000)
		close(started)
		<-ctx.Done()
		return embedlocal.Installation{}, ctx.Err()
	}
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()
	require.NoError(t, owner.Setup(0))
	<-started
	require.ErrorIs(t, owner.Setup(0), vector.ErrBuildRunning)
	status, err := owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.True(t, status.Busy)
	assert.False(t, status.CanTurnOff)
	err = owner.TurnOff(t.Context())
	require.ErrorIs(t, err, vector.ErrBuildRunning)
	require.ErrorContains(t, err, "wait for search setup or the server switch to finish")
	assert.EqualValues(t, 100, status.DownloadedBytes)
}

func embeddingRequest(t *testing.T, client *http.Client, base, method, path, contentType string, body io.Reader, want int) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, base+path, body)
	require.NoError(t, err)
	req.Header.Set("Origin", base)
	req.Header.Set("X-AgentsView-Search-Intent", "semantic")
	req.Header.Set("Content-Type", contentType)
	response, err := client.Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, want, response.StatusCode, string(data))
	return data
}

func TestLiveEmbeddingsSetupFailures(t *testing.T) {
	for _, failure := range []string{"already enabled", "configured provider", "invalid TOML", "model inspection", "config read"} {
		t.Run(failure, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			inspectionError := errors.New("model status unavailable")
			switch failure {
			case "already enabled":
				writeTestConfig(t, dir, "[vector]\nenabled=true\n")
				cfg, err = config.LoadReadOnly()
				require.NoError(t, err)
				oldInspect, oldEndpoint := inspectLocalEmbeddings, localEmbeddingEndpoint
				t.Cleanup(func() { inspectLocalEmbeddings, localEmbeddingEndpoint = oldInspect, oldEndpoint })
				inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
					return embedlocal.Status{DownloadBytes: 1000}, nil
				}
				localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
			case "model inspection":
				oldInspect := inspectLocalEmbeddings
				t.Cleanup(func() { inspectLocalEmbeddings = oldInspect })
				inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
					return embedlocal.Status{}, inspectionError
				}
			case "configured provider":
				cfg.DeploymentEmbeddings = &config.VectorEmbeddingsServerConfig{Endpoint: "https://embeddings.example/v1"}
			}
			var owner *liveVectorServing
			if failure == "already enabled" {
				owner, err = newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
				require.NoError(t, err)
				defer func() { require.NoError(t, owner.Close()) }()
				require.NotNil(t, owner.Manager(""))
			} else {
				owner = liveVectorServingFixture(t, cfg, database, vectorServing{})
			}
			if failure == "invalid TOML" {
				writeTestConfig(t, dir, "[vector\n")
				ln, port := listenLoopback(t)
				cfg.Host, cfg.Port = "127.0.0.1", port
				ts := startTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
				embeddingRequest(t, ts.Client(), ts.URL, "POST", "/api/v1/embeddings/setup", "application/json", strings.NewReader(`{}`), http.StatusBadRequest)
				return
			}
			if failure == "model inspection" {
				err := owner.Setup(0)
				require.ErrorIs(t, err, inspectionError)
				assert.NotErrorIs(t, err, vector.ErrInvalidBuildRequest)
				return
			}
			if failure == "config read" {
				require.NoError(t, os.Mkdir(filepath.Join(dir, "config.toml"), 0o700))
				var pathError *os.PathError
				err := owner.Setup(0)
				require.ErrorAs(t, err, &pathError)
				assert.NotErrorIs(t, err, vector.ErrInvalidBuildRequest)
				return
			}
			if failure == "configured provider" {
				status, err := owner.SetupStatus(t.Context())
				require.NoError(t, err)
				assert.Empty(t, status.Action)
				assert.False(t, status.CanTurnOff)
				require.ErrorIs(t, owner.TurnOff(t.Context()), vector.ErrInvalidBuildRequest)
			}
			err = owner.Setup(0)
			require.ErrorIs(t, err, vector.ErrInvalidBuildRequest)
		})
	}
}

func TestEmbeddingsSetupStatusReportsRecallAutoSetting(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		for _, pending := range []bool{false, true} {
			cfg := config.Config{}
			cfg.Vector.Embed.Recall = enabled
			cfg.DeploymentEmbeddings = &config.VectorEmbeddingsServerConfig{}
			owner := &liveVectorServing{cfg: cfg, startupPending: pending}
			status, err := owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.Equal(t, enabled, status.RecallAutoEnabled)
		}
	}
}

func TestEmbeddingsSetupStatusIdentifiesProviders(t *testing.T) {
	oldInspect := inspectLocalEmbeddings
	t.Cleanup(func() { inspectLocalEmbeddings = oldInspect })
	for _, provider := range []string{"configured", "configured CPU fallback", "configured Ollama port", "discovered Ollama", "built-in"} {
		t.Run(provider, func(t *testing.T) {
			cfg, err := config.Default()
			require.NoError(t, err)
			cfg.Vector.Enabled = true
			switch provider {
			case "configured Ollama port":
				cfg.Vector.Embeddings.Servers = map[string]config.VectorEmbeddingsServerConfig{"ollama": {Endpoint: "http://127.0.0.1:11434/v1"}}
			case "configured", "configured CPU fallback":
				cfg.Vector.Embeddings.Servers = map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: "http://127.0.0.1:30000/v1", OllamaCPUFallback: provider == "configured CPU fallback"}}
			}
			inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
				return embedlocal.Status{Installing: true, DownloadBytes: 295000000, OllamaAvailable: provider == "discovered Ollama"}, nil
			}
			status, err := embeddingsSetupStatus(t.Context(), server.EmbeddingsSetupStatus{}, cfg)
			require.NoError(t, err)
			if provider == "built-in" {
				assert.Empty(t, status.Action)
				assert.Equal(t, int64(295000000), status.MissingBytes, "built-in status discloses the shared download size")
				assert.Equal(t, "built-in", status.Provider)
				assert.True(t, status.Installing)
			} else {
				if provider == "configured" {
					assert.Equal(t, "configured", status.Provider)
				} else {
					assert.Equal(t, "ollama", status.Provider)
				}
				if provider == "discovered Ollama" {
					assert.False(t, status.Installing, "another app's install must not replace the active Ollama state")
				}
				assert.Empty(t, status.Action)
			}
		})
	}
}

func TestCLIEmbeddingsSetup(t *testing.T) {
	t.Run("retry shared server", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		dir := testDataDir(t)
		startEmbeddingsTestDaemon(t, dir, map[string]http.HandlerFunc{
			"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"setup":{"action":"turn-on","provider":"configured","server":"example.com:8080","error":"index failed"}}`)
			},
		})
		var out strings.Builder
		err := runEmbeddingsBuild(t.Context(), &out, strings.NewReader("no\n"), EmbeddingsBuildOptions{})
		require.ErrorContains(t, err, "search setup declined")
		assert.Contains(t, out.String(), "example.com:8080")
		assert.NotContains(t, out.String(), "nomic-embed-text")
	})
	for _, tc := range []struct {
		name       string
		postStatus int
		stale      bool
	}{
		{"finished-before-status", 0, false},
		{"setup-conflict", http.StatusConflict, false},
		{"finished-during-confirmation", http.StatusBadRequest, false},
		{"stale-config", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[vector]\nenabled = false\n"), 0o600))
			var reads, setupPosts, buildPosts int
			startEmbeddingsTestDaemon(t, dir, map[string]http.HandlerFunc{
				"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
					reads++
					w.Header().Set("Content-Type", "application/json")
					switch {
					case tc.postStatus != 0 && reads == 1:
						io.WriteString(w, `{"setup":{"action":"turn-on","provider":"ollama"}}`)
					case tc.postStatus == http.StatusConflict && reads == 2:
						io.WriteString(w, `{"setup":{"action":"turn-on","busy":true}}`)
					case tc.postStatus != http.StatusConflict && buildPosts == 0:
						if !tc.stale {
							if !assert.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'nomic-embed-text'\ndimension = 768\n"), 0o600)) {
								w.WriteHeader(http.StatusInternalServerError)
								return
							}
						}
						io.WriteString(w, `{"setup":{"enabled":true},"running":true}`)
					default:
						io.WriteString(w, `{"setup":{},"last_result":{}}`)
					}
				},
				"POST /api/v1/embeddings/setup": func(w http.ResponseWriter, _ *http.Request) {
					setupPosts++
					w.WriteHeader(tc.postStatus)
				},
				"POST /api/v1/embeddings/build": func(w http.ResponseWriter, _ *http.Request) {
					buildPosts++
					w.WriteHeader(http.StatusAccepted)
				},
			})
			var out strings.Builder
			err := runEmbeddingsBuild(t.Context(), &out, strings.NewReader("yes\n"), EmbeddingsBuildOptions{})
			if tc.stale {
				require.ErrorContains(t, err, "search by meaning is off")
				require.ErrorContains(t, err, "agentsview daemon restart")
				assert.Zero(t, buildPosts)
				return
			}
			require.NoError(t, err)
			if tc.postStatus == 0 {
				assert.NotContains(t, out.String(), "[y/N]")
				assert.Zero(t, setupPosts)
			} else {
				assert.Equal(t, 1, setupPosts)
			}
			if tc.postStatus == http.StatusConflict {
				assert.Contains(t, out.String(), "Search setup is already running.")
				assert.Zero(t, buildPosts)
			} else {
				assert.Equal(t, 1, buildPosts)
			}
		})
	}
	for _, tc := range []struct {
		name, provider, input, endpoint string
		missing                         int64
		flagged, enabled                bool
	}{
		{"download", "built-in", "", "", 1000001, false, false},
		{"flagged", "built-in", "yes\n", "", 0, true, false},
		{"enabled-flagged", "ollama", "yes\n", "", 0, true, true},
		{"enabled", "ollama", "", "", 0, false, true},
		{"local", "ollama", "", "http://localhost:11434/v1", 0, false, false},
		{"remote", "ollama", "", "http://other:11434/v1", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			if tc.provider == "ollama" {
				raw := fmt.Sprintf("[vector]\nenabled = %t\n[vector.embeddings]\nmodel = 'nomic-embed-text'\ndimension = 768\n", tc.enabled)
				if tc.endpoint != "" {
					raw += fmt.Sprintf("[vector.embeddings.servers.default]\nendpoint='%s'\n", tc.endpoint)
				}
				writeTestConfig(t, dir, raw)
			}
			var posts, reads int
			var approved int64
			handlers := map[string]http.HandlerFunc{
				"POST /api/v1/embeddings/build": func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusNotImplemented)
				},
				"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					reads++
					if posts == 0 {
						fmt.Fprintf(w, `{"setup":{"action":"turn-on","provider":%q,"missing_bytes":%d,"enabled":%t}}`, tc.provider, tc.missing, tc.enabled)
						return
					}
					if reads == 2 && tc.missing > 0 {
						fmt.Fprintf(w, `{"setup":{"action":"turn-on","busy":true,"downloaded_bytes":%d,"total_bytes":%d}}`, tc.missing, tc.missing)
						return
					}
					io.WriteString(w, `{"setup":{"enabled":true,"error":"inspection failed"},"last_result":{"Fill":{"Documents":3,"Chunks":4}}}`)
				},
				"POST /api/v1/embeddings/setup": func(w http.ResponseWriter, r *http.Request) {
					posts++
					var body struct {
						ApprovedBytes int64 `json:"approved_bytes"`
					}
					if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					approved = body.ApprovedBytes
					w.WriteHeader(http.StatusAccepted)
					io.WriteString(w, `{"started":true}`)
				},
			}
			startEmbeddingsTestDaemon(t, dir, handlers)
			var out strings.Builder
			err := runEmbeddingsBuild(t.Context(), &out, strings.NewReader(tc.input), EmbeddingsBuildOptions{FullRebuild: tc.flagged, Yes: tc.endpoint != ""})
			if tc.name == "remote" {
				require.ErrorContains(t, err, "search setup declined")
				assert.Zero(t, posts)
				return
			}
			if tc.flagged {
				require.ErrorContains(t, err, "--full-rebuild")
				require.ErrorContains(t, err, "agentsview index embeddings build")
				require.ErrorContains(t, err, "Settings → Embeddings → Turn on")
				assert.NotContains(t, out.String(), "[y/N]")
				assert.Zero(t, posts)
				return
			}
			require.NoError(t, err)
			assert.Contains(t, out.String(), "Embedded 3 documents (4 chunks)")
			assert.Equal(t, 1, posts)
			assert.Equal(t, tc.missing, approved)
			if tc.enabled {
				assert.Contains(t, out.String(), "Search setup is incomplete.")
				assert.NotContains(t, out.String(), "[y/N]")
				assert.NotContains(t, out.String(), "Search by meaning is off.")
			}
			if tc.missing > 0 {
				assert.Contains(t, out.String(), "2 MB")
				assert.Contains(t, out.String(), "Download: 100%")
			} else {
				assert.Contains(t, out.String(), "uses Ollama with nomic-embed-text")
			}
		})
	}
	t.Run("enabled-built-in-no-confirmation", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		dir := testDataDir(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'nomic-embed-text'\ndimension = 768\n"), 0o600))
		oldEndpoint, oldInstall := localEmbeddingEndpoint, installLocalEmbeddings
		t.Cleanup(func() { localEmbeddingEndpoint, installLocalEmbeddings = oldEndpoint, oldInstall })
		var installed bool
		localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) {
			if !installed {
				return "", embedlocal.ErrNotFound
			}
			return "http://127.0.0.1:1/v1", nil
		}
		installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			approved, err := opts.Confirm(ctx, 1000001)
			if err != nil || !approved {
				return embedlocal.Installation{}, errors.New("download declined")
			}
			installed = true
			return embedlocal.Installation{}, nil
		}
		var setupPosts int
		startEmbeddingsTestDaemon(t, dir, map[string]http.HandlerFunc{
			"POST /api/v1/embeddings/build": func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotImplemented)
			},
			"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if setupPosts == 0 {
					io.WriteString(w, `{"setup":{"action":"turn-on","provider":"built-in","missing_bytes":1000001}}`)
				} else {
					io.WriteString(w, `{"setup":{"enabled":true},"last_result":{}}`)
				}
			},
			"POST /api/v1/embeddings/setup": func(w http.ResponseWriter, r *http.Request) {
				setupPosts++
				var body struct {
					ApprovedBytes int64 `json:"approved_bytes"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.EqualValues(t, 1000001, body.ApprovedBytes)
				w.WriteHeader(http.StatusAccepted)
			},
		})
		var out strings.Builder
		err := runEmbeddingsBuild(t.Context(), &out, strings.NewReader("yes\n"), EmbeddingsBuildOptions{})
		require.NoError(t, err)
		assert.Equal(t, 1, setupPosts)
		assert.NotContains(t, out.String(), "[y/N]")
		assert.NotContains(t, out.String(), "Downloading approximately")
	})
	t.Run("inspection-error", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		dir := testDataDir(t)
		var posts int
		startEmbeddingsTestDaemon(t, dir, map[string]http.HandlerFunc{
			"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"setup":{"action":"turn-on","provider":"built-in","error":"cannot inspect model directory"}}`)
			},
			"POST /api/v1/embeddings/setup": func(w http.ResponseWriter, _ *http.Request) {
				posts++
				w.WriteHeader(http.StatusAccepted)
			},
		})
		var out strings.Builder
		err := runEmbeddingsBuild(t.Context(), &out, strings.NewReader(""), EmbeddingsBuildOptions{})
		require.Error(t, err)
		assert.NotContains(t, out.String(), "[y/N]")
		assert.Contains(t, out.String(), "cannot inspect model directory")
		assert.NotContains(t, out.String(), " MB")
		assert.Equal(t, 1, posts)
		assert.ErrorContains(t, err, "cannot inspect model directory")
	})
}

func TestCLIEmbeddingsBuildStartsBeforeStatus(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dir, "http://127.0.0.1:1")
	var builds atomic.Int32
	startEmbeddingsTestDaemon(t, dir, map[string]http.HandlerFunc{
		"POST /api/v1/embeddings/build": func(w http.ResponseWriter, _ *http.Request) {
			builds.Add(1)
			w.WriteHeader(http.StatusAccepted)
		},
		"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
			assert.EqualValues(t, 1, builds.Load(), "build must start before status is requested")
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"setup":{"enabled":true,"error":"inspection failed"},"last_result":{}}`)
		},
	})
	var out strings.Builder
	require.NoError(t, runEmbeddingsBuild(t.Context(), &out, strings.NewReader(""), EmbeddingsBuildOptions{}))
}

func TestCLIEmbeddingsSetupRequiresWritableDaemon(t *testing.T) {
	setTestHome(t, t.TempDir())
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	dir := testDataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[vector]\nenabled = false\n"), 0o600))
	var out strings.Builder
	err := runEmbeddingsBuild(t.Context(), &out, strings.NewReader("yes\n"), EmbeddingsBuildOptions{})
	require.ErrorContains(t, err, "search setup requires a writable daemon")
	assert.NotContains(t, out.String(), "[y/N]")
}

func TestCLIEmbeddingsFreshSetup(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	dbtest.SeedSessionWithMessages(t, database, "session-one", "sample", []db.Message{dbtest.UserMsg("session-one", 0, "reuse database connections")})
	encoder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" {
			http.NotFound(w, r)
			return
		}
		var request struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeEmbeddingsResponse(t, w, len(request.Input), 384)
	}))
	t.Cleanup(encoder.Close)
	oldInspect, oldEndpoint, oldInstall, oldBattery := inspectLocalEmbeddings, localEmbeddingEndpoint, installLocalEmbeddings, onBattery
	t.Cleanup(func() {
		inspectLocalEmbeddings, localEmbeddingEndpoint, installLocalEmbeddings, onBattery = oldInspect, oldEndpoint, oldInstall, oldBattery
	})
	onBattery = func() bool { return false }
	var installed atomic.Bool
	inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		if installed.Load() {
			return embedlocal.Status{}, nil
		}
		return embedlocal.Status{DownloadBytes: 100}, nil
	}
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) {
		if !installed.Load() {
			return "", embedlocal.ErrNotFound
		}
		return encoder.URL + "/v1", nil
	}
	installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		if opts.Confirm == nil {
			if installed.Load() && opts.Model == embedlocal.Granite30MModel {
				return embedlocal.Installation{DataDir: opts.DataDir, Executable: "fixture"}, nil
			}
			return embedlocal.Installation{}, errors.New("model missing")
		}
		allowed, err := opts.Confirm(ctx, 100)
		if err != nil {
			return embedlocal.Installation{}, err
		}
		if !allowed {
			return embedlocal.Installation{}, errors.New("download declined")
		}
		opts.Progress(100, 100)
		installed.Store(true)
		return embedlocal.Installation{DataDir: opts.DataDir, Executable: "fixture"}, nil
	}
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	ln, port := listenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	startTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
	writeDaemonRuntimeForTest(t, dir, "127.0.0.1", port, "test", false)
	cmd := newRootCommand()
	cmd.SetIn(strings.NewReader(""))
	out, err := executeCommand(cmd, "index", "embeddings", "build")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "[y/N]")
	cfg, err = config.LoadReadOnly()
	require.NoError(t, err)
	assert.True(t, cfg.Vector.Enabled)
	out, err = executeCommand(newRootCommand(), "session", "search", "pooling", "--hybrid", "--include-one-shot", "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"session_id":"session-one"`)
}
