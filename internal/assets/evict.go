package assets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ImageName reports whether name is a content-addressed image filename.
func ImageName(name string) bool {
	hash, ext, valid := NameDigest(name)
	return valid && allowedImageExts[ext] && hash == strings.ToLower(hash)
}

// NameDigest parses a content-addressed filename, including unsupported extensions.
func NameDigest(name string) (string, string, bool) {
	ext := filepath.Ext(name)
	hash := strings.TrimSuffix(name, ext)
	decoded, err := hex.DecodeString(hash)
	return hash, ext, filepath.Base(name) == name && len(decoded) == sha256.Size && err == nil
}

// Evicted reports whether a valid image is absent and has an eviction marker.
func Evicted(dir, ref string) bool {
	name := strings.TrimPrefix(ref, "asset://")
	if !strings.HasPrefix(ref, "asset://") || !ImageName(name) {
		return false
	}
	_, err := os.Lstat(filepath.Join(dir, name))
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	info, err := os.Lstat(filepath.Join(dir, name+".evicted"))
	return err == nil && info.Mode().IsRegular()
}

// EvictOldest removes, when over the limit, the oldest referenced images
// until their total size is at most 90 percent of maxBytes.
func EvictOldest(ctx context.Context, dir string, maxBytes int64, referenceTimes func(context.Context) (map[string]time.Time, error)) (int, error) {
	if maxBytes <= 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	type image struct {
		name     string
		size     int64
		modified time.Time
	}
	var images []image
	var total int64
	removed := 0
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		name := entry.Name()
		if !ImageName(name) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		images = append(images, image{name, info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= maxBytes {
		return removed, nil
	}
	if referenceTimes != nil {
		times, err := referenceTimes(ctx)
		if err != nil {
			return removed, err
		}
		for i := range images {
			if when, ok := times[images[i].name]; !ok || !when.IsZero() {
				images[i].modified = when
			}
		}
	}
	sort.Slice(images, func(i, j int) bool {
		if images[i].modified.Equal(images[j].modified) {
			return images[i].name < images[j].name
		}
		return images[i].modified.Before(images[j].modified)
	})
	target := maxBytes/10*9 + maxBytes%10*9/10
	for _, img := range images {
		if total <= target {
			break
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		marker := filepath.Join(dir, img.name+".evicted")
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return removed, fmt.Errorf("create eviction marker: %w", err)
		}
		if err == nil {
			if err := f.Close(); err != nil {
				return removed, err
			}
		} else {
			info, e := os.Lstat(marker)
			if e != nil || !info.Mode().IsRegular() {
				return removed, fmt.Errorf("invalid eviction marker %s", img.name)
			}
		}
		if err := os.Remove(filepath.Join(dir, img.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		total -= img.size
		removed++
	}
	return removed, nil
}
