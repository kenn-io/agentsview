package sourcefile

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	gosync "sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestS3CodexParentCacheSharesInFlightDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const uri = "s3://bucket/raw/codex/parent.jsonl"
		oldFetch := FetchS3Object
		t.Cleanup(func() { FetchS3Object = oldFetch })
		release := make(chan struct{})
		var mu gosync.Mutex
		fetches := 0
		FetchS3Object = func(string) (io.ReadCloser, error) {
			mu.Lock()
			fetches++
			mu.Unlock()
			<-release
			return io.NopCloser(strings.NewReader("parent")), nil
		}
		cache := NewS3CodexParentCache(1 << 20)
		defer cache.Close()
		dir := t.TempDir()
		const callers = 4
		errs := make(chan error, callers)
		for i := range callers {
			go func() {
				dst := filepath.Join(dir, "child"+string(rune('a'+i)))
				errs <- cache.Materialize(t.Context(), parser.S3Object{URI: uri}, dst)
			}()
		}
		// Every caller is now parked on the one download or its result.
		synctest.Wait()
		close(release)
		for range callers {
			require.NoError(t, <-errs)
		}
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 1, fetches)
	})
}

func TestS3CodexParentCacheWaitHonorsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const uri = "s3://bucket/raw/codex/parent.jsonl"
		oldFetch := FetchS3Object
		t.Cleanup(func() { FetchS3Object = oldFetch })
		release := make(chan struct{})
		FetchS3Object = func(string) (io.ReadCloser, error) {
			<-release
			return io.NopCloser(strings.NewReader("parent")), nil
		}
		cache := NewS3CodexParentCache(1 << 20)
		defer cache.Close()
		dir := t.TempDir()
		go func() {
			_ = cache.Materialize(t.Context(), parser.S3Object{URI: uri}, filepath.Join(dir, "first"))
		}()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := cache.Materialize(ctx, parser.S3Object{URI: uri}, filepath.Join(dir, "second"))
		require.ErrorIs(t, err, context.Canceled)
		close(release)
		synctest.Wait()
	})
}
