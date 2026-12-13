package kept_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/kept"
)

func TestReadsRetention(t *testing.T) {
	var reads kept.Reads[string]
	loads := 0
	load := func(context.Context) (string, error) { loads++; return "finished", nil }
	for range 2 {
		got, err := reads.Do(t.Context(), "selection", "v1", load)
		require.NoError(t, err)
		require.Equal(t, "finished", got)
	}
	require.Equal(t, 1, loads)
	_, err := reads.Do(t.Context(), "selection", "v2", load)
	require.NoError(t, err)
	require.Equal(t, 2, loads)
	reads.Clear()
	_, err = reads.Do(t.Context(), "selection", "v2", load)
	require.NoError(t, err)
	require.Equal(t, 3, loads)
}

func TestReadsExplicitSizeIncludesHiddenFields(t *testing.T) {
	type value struct {
		Hidden string `json:"-"`
	}
	reads := kept.Reads[value]{Size: func(v value) int64 { return int64(len(v.Hidden)) }}
	loads := 0
	for range 2 {
		got, err := reads.Do(t.Context(), "selection", "v1", func(context.Context) (value, error) {
			loads++
			return value{Hidden: strings.Repeat("x", (64<<20)+1)}, nil
		})
		require.NoError(t, err)
		require.Len(t, got.Hidden, (64<<20)+1)
	}
	require.Equal(t, 2, loads)
}

func TestReadsUnkept(t *testing.T) {
	for _, tc := range []struct {
		name, slot, version, value string
		err                        error
	}{
		{name: "error", slot: "s", version: "v", err: errors.New("read failed")},
		{name: "oversize", slot: "s", version: "v", value: strings.Repeat("x", 64<<20)},
		{name: "empty slot", version: "v", value: "finished"},
		{name: "empty version", slot: "s", value: "finished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads kept.Reads[string]
			loads := 0
			for range 2 {
				got, err := reads.Do(t.Context(), tc.slot, tc.version, func(context.Context) (string, error) { loads++; return tc.value, tc.err })
				require.ErrorIs(t, err, tc.err)
				require.Equal(t, tc.value, got)
			}
			require.Equal(t, 2, loads)
		})
	}
}

func TestReadsConcurrentCancellation(t *testing.T) {
	t.Run("completed", func(t *testing.T) {
		var reads kept.Reads[string]
		loads := 0
		load := func(context.Context) (string, error) { loads++; return "finished", nil }
		_, err := reads.Do(t.Context(), "selection", "v1", load)
		require.NoError(t, err)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		got, err := reads.Do(canceled, "selection", "v1", load)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, got)
		require.Equal(t, 1, loads)
	})
	for _, cancelBoth := range []bool{false, true} {
		t.Run(map[bool]string{false: "one leaves", true: "both leave"}[cancelBoth], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reads kept.Reads[int]
				var loads atomic.Int32
				release, canceled := make(chan struct{}), make(chan struct{})
				load := func(ctx context.Context) (int, error) {
					loads.Add(1)
					select {
					case <-release:
						return 500, nil
					case <-ctx.Done():
						close(canceled)
						return 0, ctx.Err()
					}
				}
				first, cancelFirst := context.WithCancel(t.Context())
				defer cancelFirst()
				second, cancelSecond := context.WithCancel(t.Context())
				defer cancelSecond()
				type result struct {
					value int
					err   error
				}
				done := make(chan result, 2)
				go func() { v, err := reads.Do(first, "s", "v1", load); done <- result{v, err} }()
				synctest.Wait()
				go func() { v, err := reads.Do(second, "s", "v1", load); done <- result{v, err} }()
				synctest.Wait()
				cancelFirst()
				require.ErrorIs(t, (<-done).err, context.Canceled)
				if cancelBoth {
					cancelSecond()
					require.ErrorIs(t, (<-done).err, context.Canceled)
					<-canceled
				} else {
					close(release)
					got := <-done
					require.NoError(t, got.err)
					require.Equal(t, 500, got.value)
				}
				require.Equal(t, int32(1), loads.Load())
			})
		})
	}
}

func TestReadsKeepsLoadAfterDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reads := kept.Reads[string]{Hold: func() (func(), bool) { return func() {}, true }}
		finish := make(chan struct{})
		loads := 0
		load := func(ctx context.Context) (string, error) {
			loads++
			select {
			case <-finish:
				return "finished", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := reads.Do(ctx, "selection", "v1", load)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		synctest.Wait()
		close(finish)
		synctest.Wait()
		got, err := reads.Do(t.Context(), "selection", "v1", load)
		require.NoError(t, err)
		require.Equal(t, "finished", got)
		require.Equal(t, 1, loads)
	})
}

func TestReadsLateOlderLoadKeepsNewerResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var disk kept.Disk
		t.Setenv("CACHE_DIRECTORY", t.TempDir())
		require.NoError(t, disk.Open("reads", "test", 1<<20, 1<<20))
		reads := kept.Reads[string]{Hold: func() (func(), bool) { return func() {}, true }}
		encode := func(v string) ([]byte, error) { return []byte(v), nil }
		decode := func(b []byte) (string, error) { return string(b), nil }
		read := func(ctx context.Context, version string, load func(context.Context) (string, error)) (string, error) {
			return reads.DoSaved(ctx, &disk, "selection", version, version, encode, decode, load)
		}
		finish := make(chan struct{})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := read(ctx, "v1", func(context.Context) (string, error) {
			<-finish
			return "old", nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		got, err := read(t.Context(), "v2", func(context.Context) (string, error) { return "new", nil })
		require.NoError(t, err)
		require.Equal(t, "new", got)
		close(finish)
		synctest.Wait()

		got, ok := reads.Get("selection", "v2")
		require.True(t, ok)
		require.Equal(t, "new", got)
		saved, ok := disk.Get("selection", "v2")
		require.True(t, ok)
		require.Equal(t, "new", string(saved))
	})
}
