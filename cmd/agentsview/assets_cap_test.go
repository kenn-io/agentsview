package main

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/sync"
)

func TestAssetsCapJob(t *testing.T) {
	dir := t.TempDir()
	assetDir := filepath.Join(dir, "assets")
	ref, _, err := assets.Put(assetDir, "image/png", make([]byte, (1<<20)+1))
	require.NoError(t, err)
	database, err := db.Open(t.Context(), filepath.Join(dir, "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	job := assetsCapJob(dir, 1, database, nil)
	require.True(t, job.RunAtStart)
	require.Equal(t, time.Minute, job.Interval)
	require.NoError(t, job.Run(t.Context()))
	require.True(t, assets.Evicted(assetDir, ref))
}

func TestAssetsCapJobWaitsForSync(t *testing.T) {
	dir := t.TempDir()
	assetDir := filepath.Join(dir, "assets")
	ref, _, err := assets.Put(assetDir, "image/png", make([]byte, (1<<20)+1))
	require.NoError(t, err)
	database, err := db.Open(t.Context(), filepath.Join(dir, "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := &sync.Engine{}
	release, err := engine.HoldExclusiveCtx(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	job := assetsCapJob(dir, 1, database, engine)
	err = job.Run(ctx)
	release()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, assets.Evicted(assetDir, ref))
	require.NoError(t, job.Run(t.Context()))
	require.True(t, assets.Evicted(assetDir, ref))
}

func TestAssetsCapDirectSyncAndPrePush(t *testing.T) {
	for _, prePush := range []bool{false, true} {
		t.Run(fmt.Sprintf("prePush=%t", prePush), func(t *testing.T) {
			cfg, database := newDirectSyncFixture(t)
			cfg.AssetsMaxMB = 1
			dir := filepath.Join(cfg.DataDir, "assets")
			ref, _, err := assets.Put(dir, "image/png", make([]byte, (1<<20)+1))
			require.NoError(t, err)
			if prePush {
				called := false
				_, err = runLocalSyncWithRebuild(t.Context(), cfg, database, false, nil,
					func() (sync.RebuildOptions, sync.RebuildCleanup, error) { return sync.RebuildOptions{}, nil, nil },
					func(bool, bool) error { called = true; require.False(t, assets.Evicted(dir, ref)); return nil })
				require.True(t, called)
			} else {
				_, _, err = runLocalSyncResult(t.Context(), cfg, database, false)
			}
			require.NoError(t, err)
			require.True(t, assets.Evicted(dir, ref))
		})
	}
}
