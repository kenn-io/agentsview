package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	olderBody := make([]byte, 600000)
	newerBody := make([]byte, 600000)
	newerBody[0] = 1
	older, _, err := assets.Put(assetDir, "image/png", olderBody)
	require.NoError(t, err)
	newer, _, err := assets.Put(assetDir, "image/png", newerBody)
	require.NoError(t, err)
	for i, ref := range []string{newer, older} {
		path := filepath.Join(assetDir, strings.TrimPrefix(ref, "asset://"))
		when := time.Unix(int64(i+1), 0)
		require.NoError(t, os.Chtimes(path, when, when))
	}
	database, err := db.Open(t.Context(), filepath.Join(dir, "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "cap", Project: "demo", Agent: "test"}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{SessionID: "cap", Ordinal: 0, Role: "user", Timestamp: "2020-01-01T00:00:00Z", Content: "![image](" + older + ")"},
		{SessionID: "cap", Ordinal: 1, Role: "user", Timestamp: "2021-01-01T00:00:00Z", Content: "![image](" + newer + ")"},
	}))
	engine := &sync.Engine{}
	release, err := engine.HoldExclusiveCtx(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	job := assetsCapJob(dir, 1, database, engine)
	err = job.Run(ctx)
	release()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, assets.Evicted(assetDir, older))
	require.False(t, assets.Evicted(assetDir, newer))
	require.NoError(t, job.Run(t.Context()))
	require.True(t, assets.Evicted(assetDir, older))
	require.False(t, assets.Evicted(assetDir, newer))
	_, _, err = assets.Put(assetDir, "image/png", olderBody)
	require.NoError(t, err)
	require.NoError(t, assetsCapJob(dir, 1, database, nil).Run(t.Context()))
	require.True(t, assets.Evicted(assetDir, older))
	require.False(t, assets.Evicted(assetDir, newer))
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
