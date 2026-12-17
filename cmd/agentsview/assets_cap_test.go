package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
)

func TestAssetsCapJob(t *testing.T) {
	dir := t.TempDir()
	assetDir := filepath.Join(dir, "assets")
	ref, _, err := assets.Put(assetDir, "image/png", make([]byte, (1<<20)+1))
	require.NoError(t, err)
	job := assetsCapJob(dir, 1)
	require.True(t, job.RunAtStart)
	require.Equal(t, time.Minute, job.Interval)
	require.NoError(t, job.Run(t.Context()))
	require.True(t, assets.Evicted(assetDir, ref))
}
