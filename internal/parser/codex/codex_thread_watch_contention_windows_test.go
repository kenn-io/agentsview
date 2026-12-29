package codex

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"golang.org/x/sys/windows"
)

func TestCodexThreadWatchWithBusyPollingThreads(t *testing.T) {
	workers := runtime.NumCPU()
	previous := runtime.GOMAXPROCS(workers + 2)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	root := t.TempDir()
	var cache codexThreadFileCache
	t.Cleanup(func() { cache.invalidate([]string{root}) })
	_, err := cache.find(t.Context(), root, revertThread)
	require.NoError(t, err)
	port := codexThreadWatches.port
	var release atomic.Bool
	var done sync.WaitGroup
	t.Cleanup(func() { release.Store(true); done.Wait() })
	ready := make(chan error, workers)
	for range workers {
		done.Go(func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			var marker windows.Overlapped
			err := windows.PostQueuedCompletionStatus(port, 0, 0, &marker)
			if err == nil {
				var bytes uint32
				var key uintptr
				var completed *windows.Overlapped
				err = windows.GetQueuedCompletionStatus(port, &bytes, &key, &completed, 10000)
			}
			ready <- err
			// Keep this OS thread runnable and associated with the port.
			for !release.Load() {
			}
			runtime.KeepAlive(&marker)
		})
		select {
		case err := <-ready:
			require.NoError(t, err)
		case <-time.After(15 * time.Second):
			t.Fatal("polling thread did not become ready")
		}
	}
	path, err := windows.UTF16PtrFromString(root)
	require.NoError(t, err)
	handle, err := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, windows.CloseHandle(handle)) })
	var before parser.CodexIndexWindowsFileBasicInfo
	require.NoError(t, windows.GetFileInformationByHandleEx(handle, windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&before)), uint32(unsafe.Sizeof(before))))
	file := filepath.Join(root, "rollout-2026-09-01T10-00-00-"+revertThread+".jsonl")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.NoError(t, windows.SetFileInformationByHandle(handle, windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&before)), uint32(unsafe.Sizeof(before))))
	paths, err := cache.find(t.Context(), root, revertThread)
	require.NoError(t, err)
	t.Logf("%d active polling threads; inventory: %v", workers, paths)
	require.Equal(t, []string{file}, paths)
}
