package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/agentsview/internal/config"
)

var (
	localEmbeddingEndpoint   = embedlocal.Endpoint
	installLocalEmbeddings   = embedlocal.Install
	stopLocalEmbeddingServer = stopOldLocalEmbeddingServer
	errLocalApprovalRequired = errors.New("local embedding download requires approval")
	// errLocalDownloadNotApproved means the local model is missing and only an
	// interactive build can approve its download. Retrying cannot clear it.
	errLocalDownloadNotApproved = errors.New("local embeddings: run agentsview index embeddings build to approve the first download")
)

func resolveLocalEmbeddings(ctx context.Context, model string, server config.VectorEmbeddingsServerConfig, approve func(context.Context, int64) (bool, error), progress func(int64, int64)) (string, error) {
	return resolveLocalEmbeddingsInstalled(ctx, model, server, approve, progress, nil)
}

func resolveLocalEmbeddingsInstalled(ctx context.Context, model string, server config.VectorEmbeddingsServerConfig, approve func(context.Context, int64) (bool, error), progress func(int64, int64), installed *embedlocal.Installation) (string, error) {
	if server.Endpoint != "" {
		return server.Endpoint, nil
	}
	opts := embedlocal.Options{Model: model, SkipOllama: server.Local}
	endpoint, err := localEmbeddingEndpoint(ctx, opts)
	restart, needsRestart := errors.AsType[*embedlocal.RestartRequiredError](err)
	if !errors.Is(err, embedlocal.ErrNotFound) && !needsRestart {
		return endpoint, err
	}
	opts.DataDir, err = embedlocal.DefaultDir()
	if err != nil {
		return "", err
	}
	if approve == nil {
		approve = func(context.Context, int64) (bool, error) {
			return false, errLocalApprovalRequired
		}
	}
	installOpts := embedlocal.InstallOptions{DataDir: opts.DataDir, Model: model, Confirm: approve, Progress: progress}
	var installation embedlocal.Installation
	if installed != nil {
		installation = *installed
	} else {
		installation, err = installLocalEmbeddings(ctx, installOpts)
	}
	if err != nil {
		if errors.Is(err, errLocalApprovalRequired) {
			return "", errLocalDownloadNotApproved
		}
		return "", err
	}
	opts.DataDir, opts.Executable = installation.DataDir, installation.Executable
	if restart == nil {
		endpoint, err = localEmbeddingEndpoint(ctx, opts)
		restart, needsRestart = errors.AsType[*embedlocal.RestartRequiredError](err)
		if !needsRestart {
			return endpoint, err
		}
	}
	if err := stopLocalEmbeddingServer(ctx, opts.DataDir, restart.PID); err != nil {
		return "", err
	}
	return localEmbeddingEndpoint(ctx, opts)
}

func stopOldLocalEmbeddingServer(ctx context.Context, dir string, pid int) error {
	manager := daemon.Manager{
		Store:    daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service},
		Discover: daemon.DiscoverOptions{RequirePIDAlive: true, Probe: daemon.ProbeOptions{ExpectedService: embedlocal.Service}},
	}
	rec, _, found, err := manager.Find(ctx)
	if err != nil {
		return err
	}
	if !found || rec.PID != pid {
		return fmt.Errorf("embedding server PID %d is no longer the recorded server", pid)
	}
	return stopDaemonProcess(rec, serveStopGraceTimeout)
}

// prepareLocalEmbeddings asks before downloading the local model. When the
// daemon reports setup it can finish, it skips the download so the build's
// setup fallback asks once and the daemon downloads the model itself.
func prepareLocalEmbeddings(ctx context.Context, cfg config.Config, name string, in *bufio.Scanner, out io.Writer) error {
	_, server, err := cfg.Vector.Embeddings.Server(name)
	if err != nil {
		return err
	}
	setupPending := false
	_, err = resolveLocalEmbeddings(ctx, cfg.Vector.Embeddings.BuiltinModel(), server, func(ctx context.Context, size int64) (bool, error) {
		_, setupPending = daemonSetupClient(ctx, cfg)
		return !setupPending && confirmScanned(in, out, fmt.Sprintf("Download approximately %d MB for local semantic search?", downloadMegabytes(size))), nil
	}, nil)
	if setupPending {
		return nil
	}
	return err
}

// daemonSetupClient returns the local daemon's client and whether it asks to
// turn search on. An unavailable daemon or status counts as no pending setup.
func daemonSetupClient(ctx context.Context, cfg config.Config) (embeddingsDaemonClient, bool) {
	if !IsLocalDaemonActive(ctx, cfg.DataDir, cfg.AuthToken) {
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
		endpoint, err := resolveLocalEmbeddings(ctx, c.BuiltinModel(), server, nil, nil)
		if err != nil {
			return nil, err
		}
		resolved := c
		deployment := server
		deployment.Endpoint = endpoint
		resolved.Servers = map[string]config.VectorEmbeddingsServerConfig{name: deployment}
		encoder, err := newVectorEncoder(resolved, name, role, retryRateLimits)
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
		// with nothing to embed does not start one. Missing files resolve
		// now, which fails without approval before the build scans.
		mu.Lock()
		current := cached
		mu.Unlock()
		if current != nil {
			return nil
		}
		status, err := inspectLocalEmbeddings(ctx, embedlocal.Options{Model: c.BuiltinModel(), SkipOllama: server.Local})
		if err != nil {
			return err
		}
		if status.Installing {
			return fmt.Errorf("%w: model download in progress", errLocalDownloadNotApproved)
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
		endpoint, err := localEmbeddingEndpoint(ctx, embedlocal.Options{Model: c.BuiltinModel(), SkipOllama: server.Local})
		if err != nil {
			return "", err
		}
		deployment := server
		deployment.Endpoint = endpoint
		return deployment.EmbedDeployment().Canonical()
	}}
}
