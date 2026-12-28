package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/kit/embedlocal"
)

func TestSharedChoiceStartsIndexing(t *testing.T) {
	clitest.SetTestHome(t, t.TempDir())
	dir := clitest.DataDir(t)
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
		clitest.WriteEmbeddingsResponse(t, w, len(request.Input), 384)
		select {
		case encoded <- struct{}{}:
		default:
		}
	}))
	defer stub.Close()
	oldInspect, oldEndpoint, oldBattery, oldInstall := vectors.InspectLocalEmbeddings, vectors.LocalEmbeddingEndpoint, vectors.OnBattery, vectors.InstallLocalEmbeddings
	t.Cleanup(func() {
		vectors.InspectLocalEmbeddings, vectors.LocalEmbeddingEndpoint, vectors.OnBattery, vectors.InstallLocalEmbeddings = oldInspect, oldEndpoint, oldBattery, oldInstall
	})
	vectors.InspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
	vectors.LocalEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
		assert.True(t, opts.SkipOllama)
		return stub.URL + "/v1", nil
	}
	vectors.InstallLocalEmbeddings = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		return embedlocal.Installation{}, nil
	}
	vectors.OnBattery = func() bool { return false }
	oldDebounce := vectors.EmbedDebounceInterval
	vectors.EmbedDebounceInterval = 10 * time.Millisecond
	t.Cleanup(func() { vectors.EmbedDebounceInterval = oldDebounce })
	owner, err := vectors.NewLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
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
	ln, port := clitest.ListenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	clitest.StartTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
	runtimetest.WriteDaemonRuntime(t, dir, "127.0.0.1", port, "test", false)
	out, err := clitest.ExecuteCommand(newRootCommand(), "index", "embeddings", "build", "--repair-invalid")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Repair")
}

func TestCLIEmbeddingsFreshSetup(t *testing.T) {
	clitest.SetTestHome(t, t.TempDir())
	dir := clitest.DataDir(t)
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
		clitest.WriteEmbeddingsResponse(t, w, len(request.Input), 384)
	}))
	t.Cleanup(encoder.Close)
	oldInspect, oldEndpoint, oldInstall, oldBattery := vectors.InspectLocalEmbeddings, vectors.LocalEmbeddingEndpoint, vectors.InstallLocalEmbeddings, vectors.OnBattery
	t.Cleanup(func() {
		vectors.InspectLocalEmbeddings, vectors.LocalEmbeddingEndpoint, vectors.InstallLocalEmbeddings, vectors.OnBattery = oldInspect, oldEndpoint, oldInstall, oldBattery
	})
	vectors.OnBattery = func() bool { return false }
	var installed atomic.Bool
	vectors.InspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		if installed.Load() {
			return embedlocal.Status{}, nil
		}
		return embedlocal.Status{DownloadBytes: 100}, nil
	}
	vectors.LocalEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) {
		if !installed.Load() {
			return "", embedlocal.ErrNotFound
		}
		return encoder.URL + "/v1", nil
	}
	vectors.InstallLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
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
	owner, err := vectors.NewLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	ln, port := clitest.ListenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	clitest.StartTestServer(t, ln, server.New(cfg, database, nil, owner.ServerOptions()...).Handler())
	runtimetest.WriteDaemonRuntime(t, dir, "127.0.0.1", port, "test", false)
	cmd := newRootCommand()
	cmd.SetIn(strings.NewReader(""))
	out, err := clitest.ExecuteCommand(cmd, "index", "embeddings", "build")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "[y/N]")
	cfg, err = config.LoadReadOnly()
	require.NoError(t, err)
	assert.True(t, cfg.Vector.Enabled)
	out, err = clitest.ExecuteCommand(newRootCommand(), "session", "search", "pooling", "--hybrid", "--include-one-shot", "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"session_id":"session-one"`)
}
