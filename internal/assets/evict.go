package assets

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func imageName(name string) bool {
	ext := filepath.Ext(name)
	hash := strings.TrimSuffix(name, ext)
	decoded, err := hex.DecodeString(hash)
	return filepath.Base(name) == name && allowedImageExts[ext] && len(decoded) == 32 && err == nil && hash == strings.ToLower(hash)
}

// Evicted reports whether a valid image is absent and has an eviction marker.
func Evicted(dir, ref string) bool {
	name := strings.TrimPrefix(ref, "asset://")
	if !strings.HasPrefix(ref, "asset://") || !imageName(name) {
		return false
	}
	_, err := os.Lstat(filepath.Join(dir, name))
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	info, err := os.Lstat(filepath.Join(dir, name+".evicted"))
	return err == nil && info.Mode().IsRegular()
}

// EvictOldest removes marked files and, when over the limit, the oldest images
// until their total size is at most 90 percent of maxBytes.
func EvictOldest(ctx context.Context, dir string, maxBytes int64) (int, error) {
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
		if !imageName(name) {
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
		marker, err := os.Lstat(filepath.Join(dir, name+".evicted"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		if err == nil && marker.Mode().IsRegular() {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return removed, err
			}
			removed++
			continue
		}
		images = append(images, image{name, info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= maxBytes {
		return removed, nil
	}
	sort.Slice(images, func(i, j int) bool {
		if images[i].modified.Equal(images[j].modified) {
			return images[i].name < images[j].name
		}
		return images[i].modified.Before(images[j].modified)
	})
	target := maxBytes - maxBytes/10
	if maxBytes%10 != 0 {
		target--
	}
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
