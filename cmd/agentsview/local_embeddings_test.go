package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func TestLocalEncoderPrepareDuringFailedInstall(t *testing.T) {
	oldEndpoint, oldInstall, oldInspect := localEmbeddingEndpoint, installLocalEmbeddings, inspectLocalEmbeddings
	t.Cleanup(func() {
		localEmbeddingEndpoint, installLocalEmbeddings, inspectLocalEmbeddings = oldEndpoint, oldInstall, oldInspect
	})
	inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		return embedlocal.Status{Installing: true, DownloadBytes: 63_000_000}, nil
	}
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
	installErr := errors.New("download failed")
	installLocalEmbeddings = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		return embedlocal.Installation{}, installErr
	}
	cfg, err := config.Default()
	require.NoError(t, err)
	encoder := lazyLocalEncoder(cfg.Vector.Embeddings, "", config.VectorEmbeddingsServerConfig{}, "", false)
	require.ErrorIs(t, encoder.Prepare(t.Context()), installErr)
}

func TestLocalEmbeddingsBuildDownload(t *testing.T) {
	oldEndpoint, oldInstall, oldInspect := localEmbeddingEndpoint, installLocalEmbeddings, inspectLocalEmbeddings
	t.Cleanup(func() {
		localEmbeddingEndpoint, installLocalEmbeddings, inspectLocalEmbeddings = oldEndpoint, oldInstall, oldInspect
	})
	for _, daemon := range []bool{false, true} {
		for _, state := range []string{"missing", "running", "full rebuild"} {
			if daemon && state == "running" {
				continue
			}
			t.Run(fmt.Sprintf("daemon=%t/%s", daemon, state), func(t *testing.T) {
				dir := testDataDir(t)
				writeTestConfig(t, dir, "[vector]\nenabled = true\n")
				seedEmbeddableArchive(t, dir)
				stub := newEmbeddingsStubServer(t, 384)
				t.Cleanup(stub.Close)
				installed, dispatched, starting := state == "running", false, false
				localEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
					assert.False(t, opts.SkipOllama)
					if !installed {
						return "", embedlocal.ErrNotFound
					}
					if starting {
						assert.Equal(t, "kennembed", opts.Executable)
						assert.NotEmpty(t, opts.DataDir)
						starting = false
					}
					return stub.URL + "/v1", nil
				}
				inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
					if installed {
						return embedlocal.Status{}, nil
					}
					return embedlocal.Status{DownloadBytes: 290_000_000}, nil
				}
				installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
					assert.False(t, opts.SkipGPUPacks)
					require.False(t, installed, "a running server needs no installation")
					require.NotNil(t, opts.Confirm)
					ok, err := opts.Confirm(ctx, 290_000_000)
					require.NoError(t, err)
					if !ok {
						return embedlocal.Installation{}, errors.New("embedding download declined; approve installation to use local embeddings")
					}
					installed, starting = true, true
					return embedlocal.Installation{DataDir: opts.DataDir, Executable: "kennembed"}, nil
				}
				if daemon {
					startEmbeddingsTestDaemon(t, dir, map[string]http.HandlerFunc{
						"POST /api/v1/embeddings/build": func(w http.ResponseWriter, _ *http.Request) {
							assert.True(t, installed)
							dispatched = true
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusAccepted)
							_, _ = io.WriteString(w, `{"started":true,"build_id":1}`)
						},
						"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
							_, _ = io.WriteString(w, `{"running":false,"build_id":1,"last_result":{}}`)
						},
					})
				}
				var out bytes.Buffer
				answer := ""
				opts := EmbeddingsBuildOptions{Yes: true}
				if state == "full rebuild" {
					opts = EmbeddingsBuildOptions{FullRebuild: true}
					answer = "y\n"
				}
				err := runEmbeddingsBuild(t.Context(), &out, strings.NewReader(answer), opts)
				if state == "running" {
					assert.NotContains(t, out.String(), "Download")
				} else {
					assert.Contains(t, out.String(), "Downloading approximately 290 MB")
				}
				require.NoError(t, err)
				if !daemon {
					assert.Contains(t, out.String(), "Embedded 2 documents")
				}
				assert.Equal(t, daemon, dispatched)
				assert.True(t, installed)
			})
		}
	}
}

func TestLocalEmbeddingsResolution(t *testing.T) {
	oldEndpoint, oldInstall := localEmbeddingEndpoint, installLocalEmbeddings
	t.Cleanup(func() { localEmbeddingEndpoint, installLocalEmbeddings = oldEndpoint, oldInstall })
	c := enabledVectorConfig(t).Vector.Embeddings
	c.Model = "nomic-embed-text"
	c.RequestDimensions = true
	c.Servers = map[string]config.VectorEmbeddingsServerConfig{"shared": {Local: true, Timeout: "5s", MaxRetries: 1, BatchSize: 32, Concurrency: 1}}
	t.Run("report leaves search free to find a restarted server", func(t *testing.T) {
		restarted := newEmbeddingsStubServer(t, 4)
		t.Cleanup(restarted.Close)
		localEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
			assert.True(t, opts.SkipOllama)
			assert.Empty(t, opts.Executable)
			return "", embedlocal.ErrNotFound
		}
		installLocalEmbeddings = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
			require.FailNow(t, "endpoint discovery installed a server")
			return embedlocal.Installation{}, nil
		}
		encoder, err := newVectorQueryEncoder(c, "")
		require.NoError(t, err)
		_, err = encoder.Endpoint(t.Context())
		require.ErrorIs(t, err, embedlocal.ErrNotFound)
		localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "http://127.0.0.1:1/v1", nil }
		endpoint, err := encoder.Endpoint(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:1/v1", endpoint)
		localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return restarted.URL + "/v1", nil }
		_, err = encoder.Encode(t.Context(), []string{"hello"})
		require.NoError(t, err)
	})
	t.Run("refresh after a server stops and report missing files", func(t *testing.T) {
		first := newEmbeddingsStubServer(t, 4)
		second := newEmbeddingsStubServer(t, 4)
		t.Cleanup(first.Close)
		t.Cleanup(second.Close)
		discoveries := 0
		localEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
			assert.True(t, opts.SkipOllama)
			discoveries++
			if discoveries == 1 {
				return first.URL + "/v1", nil
			}
			return second.URL + "/v1", nil
		}
		installLocalEmbeddings = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
			assert.Equal(t, 1, discoveries)
			return embedlocal.Installation{}, nil
		}
		encode, err := newVectorQueryEncoder(c, "")
		require.NoError(t, err)
		assert.Zero(t, discoveries)
		_, err = encode.Encode(t.Context(), []string{"hello"})
		require.NoError(t, err)
		endpoint, err := encode.Endpoint(t.Context())
		require.NoError(t, err)
		assert.Equal(t, first.URL+"/v1", endpoint)
		first.Close()
		_, err = encode.Encode(t.Context(), []string{"hello"})
		require.ErrorAs(t, err, new(*embedclient.TransportError))
		assert.Equal(t, 1, discoveries)
		vectors, err := encode.Encode(t.Context(), []string{"hello"})
		require.NoError(t, err)
		assert.Equal(t, [][]float32{{1, 1, 1, 1}}, vectors)
		assert.Equal(t, 2, discoveries)
		endpoint, err = encode.Endpoint(t.Context())
		require.NoError(t, err)
		assert.Equal(t, second.URL+"/v1", endpoint)

		localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "", embedlocal.ErrNotFound }
		installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			require.NotNil(t, opts.Confirm)
			_, err := opts.Confirm(ctx, 290_000_000)
			return embedlocal.Installation{}, fmt.Errorf("install: %w", err)
		}
		encoders, err := vectorDocumentEncoderSet(c)
		require.NoError(t, err)
		_, err = encoders.ByName["shared"].Encode(t.Context(), []string{"hello"})
		require.ErrorIs(t, err, errLocalModelMissing)
		second.Close()
		_, err = encode.Encode(t.Context(), []string{"hello"})
		require.ErrorIs(t, err, errLocalModelMissing)
		require.ErrorIs(t, err, db.ErrSemanticUnavailable, "replica query encoders expose the fallback classification directly")
		cause := errors.New("install lock failed")
		installLocalEmbeddings = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
			return embedlocal.Installation{}, fmt.Errorf("install interrupted: %w", cause)
		}
		_, err = encoders.ByName["shared"].Encode(t.Context(), []string{"hello"})
		require.ErrorIs(t, err, cause)
	})
	t.Run("prepare fails on a missing model before any encode", func(t *testing.T) {
		oldInspect := inspectLocalEmbeddings
		t.Cleanup(func() { inspectLocalEmbeddings = oldInspect })
		var missingBytes int64
		inspectLocalEmbeddings = func(_ context.Context, opts embedlocal.Options) (embedlocal.Status, error) {
			assert.True(t, opts.SkipOllama)
			return embedlocal.Status{DownloadBytes: missingBytes}, nil
		}
		discoveries := 0
		localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) {
			discoveries++
			return "", embedlocal.ErrNotFound
		}
		installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			_, err := opts.Confirm(ctx, missingBytes)
			return embedlocal.Installation{}, err
		}
		encoders, err := vectorDocumentEncoderSet(c)
		require.NoError(t, err)
		prepare := encoders.ByName["shared"].Prepare
		require.NotNil(t, prepare)

		require.NoError(t, prepare(t.Context()))
		assert.Zero(t, discoveries, "installed files must not start a server before a batch encodes")

		missingBytes = 290_000_000
		require.ErrorIs(t, prepare(t.Context()), errLocalModelMissing)
		assert.Equal(t, 1, discoveries)
	})
	t.Run("cancellation does not wait for another discovery", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var enteredOnce sync.Once
		localEmbeddingEndpoint = func(ctx context.Context, _ embedlocal.Options) (string, error) {
			enteredOnce.Do(func() { close(entered) })
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-release:
				return "", context.Canceled
			}
		}
		encode, err := newVectorQueryEncoder(c, "")
		require.NoError(t, err)
		firstCtx, cancelFirst := context.WithCancel(t.Context())
		var workers sync.WaitGroup
		defer func() {
			close(release)
			cancelFirst()
			workers.Wait()
		}()
		workers.Go(func() { _, _ = encode.Encode(firstCtx, []string{"first"}) })
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "first caller did not enter discovery")
		}
		secondCtx, cancelSecond := context.WithCancel(t.Context())
		cancelSecond()
		secondDone := make(chan error, 1)
		workers.Go(func() {
			_, err := encode.Encode(secondCtx, []string{"second"})
			secondDone <- err
		})
		select {
		case err := <-secondDone:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "canceled caller waited for another discovery")
		}
	})
}

func TestOptionalLocalUpgradeKeepsModelAvailable(t *testing.T) {
	setTestHome(t, t.TempDir())
	oldEndpoint, oldInstall := localEmbeddingEndpoint, installLocalEmbeddings
	t.Cleanup(func() { localEmbeddingEndpoint, installLocalEmbeddings = oldEndpoint, oldInstall })
	localEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
		if opts.Executable == "" {
			return "", embedlocal.ErrNotFound
		}
		return "http://localhost:8000/v1", nil
	}
	installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		if opts.Confirm != nil {
			// A usable cached server survives a declined upgrade.
			_, _ = opts.Confirm(ctx, 100)
		}
		return embedlocal.Installation{Executable: "cached"}, nil
	}
	endpoint, err := resolveLocalEmbeddings(t.Context(), embedlocal.Granite30MModel, config.VectorEmbeddingsServerConfig{}, embedconfig.RoleQuery, nil, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, endpoint)
}
