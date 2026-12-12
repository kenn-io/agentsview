package kept

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDiskEvictsLeastRecentlyOpened(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	var disk Disk
	require.NoError(t, disk.Open("test-usage", "mirror", 1024, 0))
	disk.maxBytes = int64(2 * (len(disk.reports.disk.header("v1")) + len("one")))
	disk.Put("first", "v1", []byte("one"))
	disk.Put("second", "v1", []byte("two"))
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(disk.reports.disk.path("first"), old, old))
	payload, ok := disk.Get("first", "v1")
	require.True(t, ok)
	require.Equal(t, "one", string(payload))
	require.NoError(t, os.Chtimes(disk.reports.disk.path("second"), old, old))
	disk.Put("third", "v1", []byte("six"))
	_, ok = disk.Get("second", "v1")
	require.False(t, ok)
	require.NoError(t, os.Chtimes(disk.reports.disk.path("third"), old, old))
	info, err := os.Stat(disk.reports.disk.path("first"))
	require.NoError(t, err)
	var trimmed Disk
	require.NoError(t, trimmed.Open("test-usage", "mirror", 1024, info.Size()))
	_, ok = trimmed.Get("third", "v1")
	require.False(t, ok)
	payload, ok = trimmed.Get("first", "v1")
	require.True(t, ok)
	require.Equal(t, "one", string(payload))
}

func TestDiskLimitsAndUnavailableDirectory(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	var disk Disk
	require.NoError(t, disk.Open("test-usage", "mirror", 128, 0))
	require.False(t, disk.Put("large", "v", make([]byte, 128)))
	require.True(t, disk.Put("boundary", "v", make([]byte, 128-len(disk.reports.disk.header("v")))))
	_, err := os.Stat(disk.reports.disk.path("large"))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(disk.reports.disk.path("large"), append(disk.reports.disk.header("v"), make([]byte, 128)...), 0o600))
	_, ok := disk.Get("large", "v")
	require.False(t, ok)
	require.True(t, disk.Put("small", "v", []byte("body")))
	t.Setenv("CACHE_DIRECTORY", disk.reports.disk.path("small"))
	var unavailable Disk
	require.Error(t, unavailable.Open("test-usage", "mirror", 128, 0))
	require.False(t, unavailable.Put("small", "v", []byte("body")))
	_, ok = unavailable.Get("small", "v")
	require.False(t, ok)
}

func TestReadsDoSaved(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	var disk Disk
	require.NoError(t, disk.Open("saved-reads", "archive", 1024, 0))
	encode := func(s string) ([]byte, error) { return []byte(s), nil }
	decode := func(b []byte) (string, error) {
		if string(b) == "corrupt" {
			return "", errors.New("corrupt")
		}
		return string(b), nil
	}
	loads := 0
	load := func(context.Context) (string, error) { loads++; return "fresh", nil }
	var first Reads[string]
	got, err := first.DoSaved(t.Context(), &disk, "slot", "memory1", "saved1", encode, decode, load)
	require.NoError(t, err)
	require.Equal(t, "fresh", got)
	var second Reads[string]
	got, err = second.DoSaved(t.Context(), &disk, "slot", "memory2", "saved1", encode, decode, load)
	require.NoError(t, err)
	require.Equal(t, "fresh", got)
	require.Equal(t, 1, loads)
	path := disk.reports.disk.path("slot")
	old := time.Now().Add(-31 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(path, old, old))
	encodeCalls := 0
	countEncode := func(s string) ([]byte, error) { encodeCalls++; return []byte(s), nil }
	_, err = second.DoSaved(t.Context(), &disk, "slot", "memory2", "saved1", countEncode, decode, load)
	require.NoError(t, err)
	require.Zero(t, encodeCalls)
	disk.Sweep(time.Now())
	var third Reads[string]
	_, err = third.DoSaved(t.Context(), &disk, "slot", "memory3", "saved1", encode, decode, load)
	require.NoError(t, err)
	require.Equal(t, 1, loads)
	require.NoError(t, os.Remove(path))
	_, err = third.DoSaved(t.Context(), &disk, "slot", "memory3", "saved1", encode, decode, load)
	require.NoError(t, err)
	var fourth Reads[string]
	_, err = fourth.DoSaved(t.Context(), &disk, "slot", "memory4", "saved1", encode, decode, load)
	require.NoError(t, err)
	require.Equal(t, 1, loads)
	var fifth Reads[string]
	_, err = fifth.DoSaved(t.Context(), &disk, "slot", "memory5", "saved2", encode, decode, load)
	require.NoError(t, err)
	require.Equal(t, 2, loads)
	disk.Put("slot", "saved2", []byte("corrupt"))
	var sixth Reads[string]
	_, err = sixth.DoSaved(t.Context(), &disk, "slot", "memory6", "saved2", encode, decode, load)
	require.NoError(t, err)
	require.Equal(t, 3, loads)
}

func TestLoadJSON(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	var disk Disk
	require.NoError(t, disk.Open("test-search", "archive", 1024, 0))
	loads := 0
	load := func() ([]string, error) { loads++; return nil, nil }
	_, retain, err := LoadJSON(&disk, "search", "v1", nil, load)
	require.NoError(t, err)
	require.True(t, retain)
	_, retain, err = LoadJSON(&disk, "search", "v1", func() bool { return false }, load)
	require.NoError(t, err)
	require.False(t, retain)
	require.Equal(t, 1, loads)
	data, err := json.Marshal(map[string]string{"future": "snippet"})
	require.NoError(t, err)
	disk.Put("future", "v1", data)
	got, retain, err := LoadJSON(&disk, "future", "v1", nil, func() ([]string, error) { return []string{"current"}, nil })
	require.NoError(t, err)
	require.True(t, retain)
	require.Equal(t, []string{"current"}, got)
}

func TestDiskOpenWhileInUse(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	for _, operation := range []string{"enabled", "read-write-sweep"} {
		t.Run(operation, func(t *testing.T) {
			var disk Disk
			require.False(t, disk.Enabled())
			start := make(chan struct{})
			// Repeat opens to exercise initialization while the other worker uses the cache.
			openErrors := make(chan error, 32)
			var workers sync.WaitGroup
			workers.Go(func() {
				<-start
				for range 32 {
					openErrors <- disk.Open("concurrent-cache", operation, 1024, 4096)
				}
			})
			workers.Go(func() {
				<-start
				for range 200 {
					if operation == "enabled" {
						disk.Enabled()
						continue
					}
					disk.Put("selection", "v1", []byte("saved"))
					disk.Get("selection", "v1")
					disk.Keep("selection", "v1", func() ([]byte, error) { return []byte("saved"), nil })
					disk.Sweep(time.Now())
				}
			})
			close(start)
			workers.Wait()
			close(openErrors)
			for err := range openErrors {
				require.NoError(t, err)
			}
			require.True(t, disk.Enabled())
			require.True(t, disk.Put("selection", "v1", []byte("saved")))
			payload, ok := disk.Get("selection", "v1")
			require.True(t, ok)
			require.Equal(t, "saved", string(payload))
		})
	}
}

func TestUpdatePartsKeepsConcurrentWindowsAndDropsStale(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	var disk Disk
	require.NoError(t, disk.Open("test-parts", "mirror", 1<<20, 0))
	size := func(int) int64 { return 1 }
	versions := map[string]string{"a": "1", "b": "1", "c": "1"}
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			UpdateParts(&disk, "slot", "v1", versions, nil, []Part[int]{{ID: id, Fingerprint: "1", Value: 1}}, size)
		}()
	}
	wg.Wait()
	require.Len(t, LoadParts[int](&disk, "slot", "v1"), 3)

	// A part both writers hold takes the caller's copy.
	UpdateParts(&disk, "slot", "v1", versions, nil, []Part[int]{{ID: "a", Fingerprint: "1", Value: 7}}, size)
	require.Equal(t, 7, LoadParts[int](&disk, "slot", "v1")["a"].Value)

	// A deletion alone rewrites the file; a changed fingerprint drops the saved part, and a gone id is dropped; parts outside versions stay otherwise.
	UpdateParts(&disk, "slot", "v1", map[string]string{"a": "2", "b": "1"}, map[string]bool{"c": true}, nil, size)
	got := LoadParts[int](&disk, "slot", "v1")
	require.Len(t, got, 1)
	require.Contains(t, got, "b")

	// Nothing filled and nothing dropped writes nothing.
	before, err := os.Stat(disk.reports.disk.path("slot"))
	require.NoError(t, err)
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(disk.reports.disk.path("slot"), old, old))
	UpdateParts(&disk, "slot", "v1", map[string]string{"b": "1", "z": "1"}, nil, nil, size)
	after, err := os.Stat(disk.reports.disk.path("slot"))
	require.NoError(t, err)
	require.Equal(t, before.Size(), after.Size())
	require.True(t, after.ModTime().Before(time.Now().Add(-30*time.Minute)))
}
