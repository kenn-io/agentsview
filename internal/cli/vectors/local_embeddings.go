package vectors

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

var (
	LocalEmbeddingEndpoint = embedlocal.Endpoint
	InstallLocalEmbeddings = embedlocal.Install
	errLocalModelMissing   = db.NewSemanticUnavailableError("the local model is missing; the next index build downloads it")
)

func resolveLocalEmbeddings(ctx context.Context, model string, server config.VectorEmbeddingsServerConfig, role embedconfig.Role, approve func(context.Context, int64) (bool, error), progress func(int64, int64)) (string, error) {
	if server.Endpoint != "" {
		return server.Endpoint, nil
	}
	opts := embedlocal.Options{Model: model, SkipOllama: server.Local}
	endpoint, err := LocalEmbeddingEndpoint(ctx, opts)
	if !errors.Is(err, embedlocal.ErrNotFound) {
		return endpoint, err
	}
	opts.DataDir, err = embedlocal.DefaultDir()
	if err != nil {
		return "", err
	}
	if approve == nil {
		approve = func(context.Context, int64) (bool, error) {
			if role == embedconfig.RoleDocument {
				return true, nil
			}
			return false, errLocalModelMissing
		}
	}
	installation, err := InstallLocalEmbeddings(ctx, embedlocal.InstallOptions{DataDir: opts.DataDir, Model: model, Confirm: approve, Progress: progress})
	if err != nil {
		return "", err
	}
	opts.DataDir, opts.Executable = installation.DataDir, installation.Executable
	return LocalEmbeddingEndpoint(ctx, opts)
}

// Let a daemon with pending setup own the download and activation.
func prepareLocalEmbeddings(ctx context.Context, cfg config.Config, name string, out io.Writer) error {
	_, server, err := cfg.Vector.Embeddings.Server(name)
	if err != nil {
		return err
	}
	setupPending := false
	_, err = resolveLocalEmbeddings(ctx, cfg.Vector.Embeddings.BuiltinModel(), server, embedconfig.RoleDocument, func(ctx context.Context, size int64) (bool, error) {
		_, setupPending = daemonSetupClient(ctx, cfg)
		if !setupPending {
			fmt.Fprintf(out, "Downloading approximately %d MB for local semantic search.\n", downloadMegabytes(size))
		}
		return !setupPending, nil
	}, nil)
	if setupPending {
		return nil
	}
	return err
}

// daemonSetupClient returns the local daemon's client and whether it asks to
// turn search on. An unavailable daemon or status counts as no pending setup.
func daemonSetupClient(ctx context.Context, cfg config.Config) (embeddingsDaemonClient, bool) {
	if !runtimestate.IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
		return embeddingsDaemonClient{}, false
	}
	client, err := resolveEmbeddingsDaemonClient(ctx, cfg)
	if err != nil {
		return client, false
	}
	status, err := client.status(ctx)
	return client, err == nil && status.Setup != nil && status.Setup.Action == "turn-on"
}

func downloadMegabytes(size int64) int64 { return (size + 999999) / 1000000 }

func lazyLocalEncoder(c config.VectorEmbeddingsConfig, name string, server config.VectorEmbeddingsServerConfig, role embedconfig.Role, retryRateLimits bool) vectorEncoder {
	var mu sync.Mutex
	var cached *vectorEncoder
	resolve := func(ctx context.Context) (*vectorEncoder, error) {
		mu.Lock()
		current := cached
		mu.Unlock()
		if current != nil {
			return current, nil
		}
		endpoint, err := resolveLocalEmbeddings(ctx, c.BuiltinModel(), server, role, nil, nil)
		if err != nil {
			return nil, err
		}
		resolved := c
		deployment := server
		deployment.Endpoint = endpoint
		resolved.Servers = map[string]config.VectorEmbeddingsServerConfig{name: deployment}
		encoder, err := NewVectorEncoder(resolved, name, role, retryRateLimits)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		if cached == nil {
			cached = &encoder
		}
		return cached, nil
	}
	return vectorEncoder{Encode: func(ctx context.Context, texts []string) ([][]float32, error) {
		current, err := resolve(ctx)
		if err != nil {
			return nil, err
		}
		vectors, err := current.Encode(ctx, texts)
		if _, ok := errors.AsType[*embedclient.TransportError](err); ok {
			mu.Lock()
			if cached == current {
				cached = nil
			}
			mu.Unlock()
		}
		return vectors, err
	}, Prepare: func(ctx context.Context) error {
		// Installed files need no server until a batch encodes, so a build
		// with nothing to embed does not start one. Check for a usable
		// installation before scanning if files appear to be missing.
		mu.Lock()
		current := cached
		mu.Unlock()
		if current != nil {
			return nil
		}
		status, err := InspectLocalEmbeddings(ctx, embedlocal.Options{Model: c.BuiltinModel(), SkipOllama: server.Local})
		if err != nil {
			return err
		}
		if status.OllamaAvailable || status.DownloadBytes == 0 {
			return nil
		}
		_, err = resolve(ctx)
		return err
	}, Endpoint: func(ctx context.Context) (string, error) {
		// A report reads the server search picked, or looks one up without
		// picking it, so a later search still rediscovers after a restart.
		mu.Lock()
		current := cached
		mu.Unlock()
		if current != nil {
			return current.Endpoint(ctx)
		}
		endpoint, err := LocalEmbeddingEndpoint(ctx, embedlocal.Options{Model: c.BuiltinModel(), SkipOllama: server.Local})
		if err != nil {
			return "", err
		}
		deployment := server
		deployment.Endpoint = endpoint
		return deployment.EmbedDeployment().Canonical()
	}}
}
